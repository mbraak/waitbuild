// waitbuild waits until every check reported to GitHub for a commit has
// finished and reports the results: GitHub Actions workflow runs, check runs
// from other GitHub Apps (SonarCloud, Aikido, ...) and commit statuses from
// services such as CircleCI.
//
// It is meant to be started from a repository's pre-push git hook, but can also
// be run by hand:
//
//	waitbuild            # waits for the build of HEAD
//	waitbuild -sha <sha> # waits for the build of a specific commit
//	waitbuild -pr        # prints the URL of the pull request for HEAD
//
// The waitbuild-menubar app runs it with -repo, -sha and -if-rerun to pick up
// builds that were rerun on GitHub after waitbuild reported them.
//
// Authentication: GITHUB_TOKEN or GH_TOKEN, falling back to `gh auth token`.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	gogit "github.com/go-git/go-git/v5"
	"github.com/google/go-github/v90/github"
	"github.com/mbraak/waitbuild/internal/watch"
)

var successConclusions = map[string]bool{
	"success": true,
	"skipped": true,
	"neutral": true,
	"on_hold": true, // a CircleCI workflow waiting for a manual approval
}

// actionsAppSlug is the GitHub App that creates check runs for GitHub Actions
// jobs. Those are already covered by the workflow runs, so they are skipped
// when listing check runs to avoid reporting every job twice.
const actionsAppSlug = "github-actions"

// check is one unit of CI reported to GitHub for a commit: a GitHub Actions
// workflow run, a check run created by another GitHub App, or a commit status.
type check struct {
	key        string // stable identity across polls
	name       string
	status     string // as reported by GitHub; "completed" once finished
	conclusion string // set once completed
	url        string
	app        string // slug of the GitHub App that created a check run
}

// quiet suppresses the progress and result output on stdout (-quiet), as well
// as the message for a failed build. Other errors are still written to stderr
// and the exit code is unaffected.
var quiet bool

// errFailed and errCancelled are returned by run for a build that finished
// without succeeding. They are part of the result, so -quiet suppresses
// errFailed; errCancelled is never shown, as a cancelled build (usually
// superseded by a newer push) needs no attention.
var (
	errFailed    = errors.New("one or more checks did not succeed")
	errCancelled = errors.New("one or more checks were cancelled")
	// errNoCI means that a repository without GitHub Actions workflows got
	// no checks at all: it most likely has no CI, so there is no build to
	// wait for.
	errNoCI = errors.New("no checks appeared and the repository has no GitHub Actions workflows")
	// errNoChecks means that no check appeared for the commit in a repository
	// with workflows. When GitHub has the commit, its workflows simply do not
	// run for it (they may only run on other branches or events).
	errNoChecks = errors.New("no checks appeared")
)

// printf writes progress output to stdout unless -quiet was given. It looks
// up os.Stdout on every call so that tests can redirect it.
func printf(format string, args ...any) {
	if quiet {
		return
	}
	fmt.Fprintf(os.Stdout, format, args...)
}

func (c check) done() bool { return c.status == "completed" }
func (c check) ok() bool   { return successConclusions[c.conclusion] }

// cancelled reports whether the check was cancelled, for example because a
// newer push superseded it.
func (c check) cancelled() bool { return c.conclusion == "cancelled" }

// state describes the check for the progress output.
func (c check) state() string {
	if c.done() {
		return "completed (" + c.conclusion + ")"
	}
	return c.status
}

func main() {
	sha := flag.String("sha", "", "commit to wait for (default: HEAD)")
	branch := flag.String("branch", "", "branch name, for display only (default: current branch)")
	repo := flag.String("repo", "", "`owner/repo` on GitHub, instead of the origin remote of the current repository; requires -sha")
	ifRerun := flag.Bool("if-rerun", false, "exit right away, without recording or reporting anything, unless the build looks rerun: a check is queued or in progress, or every check now succeeds (used by waitbuild-menubar on builds that did not succeed)")
	interval := flag.Duration("interval", 10*time.Second, "poll interval")
	appearTimeout := flag.Duration("appear-timeout", 3*time.Minute, "how long to wait for the first check to show up")
	timeout := flag.Duration("timeout", 45*time.Minute, "overall timeout")
	notify := flag.Bool("notify", false, "show a desktop notification (macOS) when the build finishes")
	testNotify := flag.Bool("test-notify", false, "send a test desktop notification and exit")
	printPR := flag.Bool("pr", false, "print the URL of the pull request for the commit and exit (with -repo, -sha is required)")
	flag.BoolVar(&quiet, "quiet", false, "print nothing to the console; only the exit code (and -notify) report the result")
	flag.Parse()

	if *printPR {
		if err := printPullRequest(*sha, *repo); err != nil {
			fmt.Fprintln(os.Stderr, "waitbuild:", err)
			os.Exit(1)
		}
		return
	}

	if *testNotify {
		if err := testNotification(); err != nil {
			fmt.Fprintln(os.Stderr, "waitbuild:", err)
			os.Exit(1)
		}
		return
	}

	if err := run(*sha, *branch, *repo, *ifRerun, *interval, *appearTimeout, *timeout, *notify); err != nil {
		if showError(err) {
			fmt.Fprintln(os.Stderr, "waitbuild:", err)
		}
		os.Exit(1)
	}
}

// showError reports whether main writes the error returned by run to stderr.
func showError(err error) bool {
	switch {
	case errors.Is(err, errCancelled):
		return false
	case errors.Is(err, errFailed):
		return !quiet
	}
	return true
}

// run waits for the build of sha in repo ("owner/repo"). An empty sha, branch
// or repo is taken from the git repository in the working directory. With
// ifRerun, it returns nil without doing anything unless the build looks
// rerun (see rerunLikely).
func run(sha, branch, repo string, ifRerun bool, interval, appearTimeout, timeout time.Duration, notify bool) error {
	var owner string
	circleBranch := branch // the real branch, if known, to find CircleCI pipelines by
	if repo != "" {
		var err error
		if owner, repo, err = splitRepo(repo, sha); err != nil {
			return err
		}
		if branch == "" {
			branch = sha[:min(10, len(sha))]
		}
	} else {
		info, err := repoInfo()
		if err != nil {
			return err
		}
		if sha == "" {
			sha = info.sha
		}
		if branch == "" {
			branch = info.branch
		}
		if circleBranch == "" && branch != "HEAD" {
			circleBranch = branch
		}
		if owner, repo, err = parseGitHubRemote(info.remote); err != nil {
			return err
		}
	}
	token, err := githubToken()
	if err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	client, err := newGitHubClient(token)
	if err != nil {
		return fmt.Errorf("creating GitHub client: %w", err)
	}

	circle := newCircleCI(owner, repo, circleBranch)
	// Recording only starts with the first poll, so a warning from the
	// rerun check below still reaches the watch file.
	rec := newRecorder(owner, repo, branch, sha)
	if circle != nil {
		circle.warn = func(msg string) {
			printf("waitbuild: %s; watching without CircleCI. Create a new token at %s and run `circleci setup`\n", msg, circleCITokensURL)
			rec.warn(msg)
		}
	}
	circle.checkToken(ctx)

	if ifRerun {
		checks, err := listChecks(ctx, client, circle, owner, repo, sha)
		if err != nil {
			return err
		}
		if !rerunLikely(checks, recordedChecks(owner, repo, sha)) {
			return nil
		}
	}

	hasWorkflows, err := hasActionsWorkflows(ctx, client, owner, repo)
	if err != nil {
		return err
	}
	printf("waitbuild: waiting for the build of %s (%s) in %s/%s\n", branch, sha[:min(10, len(sha))], owner, repo)
	if !hasWorkflows {
		printf("waitbuild: %s/%s has no GitHub Actions workflows, waiting for commit statuses and check runs only\n", owner, repo)
	}

	onPoll := rec.recordPolls(func() string {
		return missingPullRequestURL(ctx, client, owner, repo, sha, circleBranch)
	})
	checks, err := waitForChecks(ctx, client, circle, owner, repo, sha, interval, appearTimeout, hasWorkflows, onPoll)
	if errors.Is(err, errNoCI) {
		// Not a problem worth showing: forget the build instead of
		// recording it as failed.
		rec.remove()
		printf("waitbuild: no checks appeared for %s within %s; %s/%s seems to have no CI\n", sha[:min(10, len(sha))], appearTimeout, owner, repo)
		return nil
	}
	if errors.Is(err, errNoChecks) {
		// Listing the pull requests of a commit fails when GitHub does not
		// have it, for example because it was not pushed.
		prURL, prErr := findPullRequest(ctx, client, owner, repo, sha)
		if prErr != nil && commitNotFound(prErr) {
			// The push never arrived: the pre-push hook runs before
			// the remote can reject it. There is no build to show, so
			// forget it, but still report the error to the terminal.
			rec.remove()
			return err
		}
		if prErr == nil {
			// The commit was pushed but no workflow ran for it, for
			// example because they only run for pull requests or on
			// other branches. Only show it when a pull request can be
			// created, which may start them.
			if prURL == "" {
				if createPRURL := createPullRequestURL(ctx, client, owner, repo, circleBranch); createPRURL != "" {
					rec.noChecks(createPRURL)
					printf("waitbuild: no checks appeared for %s within %s; create a pull request to run the workflows of %s/%s: %s\n", sha[:min(10, len(sha))], appearTimeout, owner, repo, createPRURL)
					return nil
				}
			}
			rec.remove()
			printf("waitbuild: no checks appeared for %s within %s; the workflows of %s/%s probably do not run for it\n", sha[:min(10, len(sha))], appearTimeout, owner, repo)
			return nil
		}
	}
	if err != nil {
		rec.fail(err)
		return err
	}

	ok, failed := true, false
	width := nameWidth(checks)
	printf("waitbuild: build of %s finished\n", branch)
	for _, c := range checks {
		mark := "✔"
		switch {
		case c.cancelled():
			mark = "⊘"
			ok = false
		case !c.ok():
			mark = "✘"
			ok, failed = false, true
		}
		printf("  %s %-*s %-10s %s\n", mark, width, c.name, c.conclusion, c.url)
	}

	// Look again: a pull request may have been created during the build.
	prURL, prErr := findPullRequest(ctx, client, owner, repo, sha)
	url := notifyURL(prURL, owner, repo, sha, checks)
	createPRURL := ""
	if prErr == nil && prURL == "" {
		createPRURL = createPullRequestURL(ctx, client, owner, repo, circleBranch)
	}
	rec.finish(ok, url, createPRURL)
	// A cancelled build (usually superseded by a newer push) needs no
	// attention, so it gets no notification.
	if notify && (ok || failed) {
		title, icon := fmt.Sprintf("Build of %s succeeded", branch), iconSuccess
		if failed {
			title, icon = fmt.Sprintf("Build of %s FAILED", branch), iconFailure
		}
		desktopNotify(title, fmt.Sprintf("%s/%s @ %s", owner, repo, sha[:min(10, len(sha))]), url, iconFile(icon))
	}
	switch {
	case failed:
		return errFailed
	case !ok:
		return errCancelled
	}
	return nil
}

// rerunLikely reports whether the checks of a build that did not succeed
// show that it was rerun: a check is running again, or the rerun already
// finished and every check now succeeds.
//
// recorded are the checks of the finished watch file, if any. A check that
// was already unfinished there (waitbuild gave up on it, for example after a
// timeout) is not running again; it is stuck, as happens with checks of
// external apps that never complete. Counting it would make the
// waitbuild-menubar app wait for the build again every time it checks.
func rerunLikely(checks []check, recorded []watch.Check) bool {
	if len(checks) == 0 {
		return false
	}
	stuck := map[watch.Check]bool{}
	for _, c := range recorded {
		if !c.Done() {
			stuck[watch.Check{Name: c.Name, URL: c.URL}] = true
		}
	}
	allOK := true
	for _, c := range checks {
		if !c.done() && !stuck[watch.Check{Name: c.name, URL: c.url}] {
			return true
		}
		if !c.done() || !c.ok() {
			allOK = false
		}
	}
	return allOK
}

// recordedChecks returns the checks of the finished watch file of sha, or nil
// when there is none.
func recordedChecks(owner, repo, sha string) []watch.Check {
	dir, err := watch.Dir()
	if err != nil {
		return nil
	}
	w, ok := watch.Get(dir, owner, repo, sha)
	if !ok || !w.Finished {
		return nil
	}
	return w.Checks
}

// nameWidth returns the column width for check names, so that long commit
// status contexts such as "ci/circleci: database-and-api-integrity" line up.
func nameWidth(checks []check) int {
	width := 30
	for _, c := range checks {
		if n := len([]rune(c.name)); n > width {
			width = n
		}
	}
	return width
}

// requestTimeout bounds every API request. Without it a request that was in
// flight when the machine went to sleep can hang until the overall timeout,
// while the menu bar app keeps showing the build as running.
const requestTimeout = 30 * time.Second

// newGitHubClient is a variable so tests can point the client at a fake server.
var newGitHubClient = func(token string) (*github.Client, error) {
	return github.NewClient(github.WithAuthToken(token), github.WithTimeout(requestTimeout))
}

// hasActionsWorkflows reports whether the repository has any GitHub Actions
// workflows. A repository without them can still have a build, reported as
// commit statuses (CircleCI) or check runs (other GitHub Apps), so this only
// tunes the output and decides whether nothing appearing is an error (with
// workflows) or means the repository has no CI (without).
func hasActionsWorkflows(ctx context.Context, client *github.Client, owner, repo string) (bool, error) {
	wfs, _, err := client.Actions.ListWorkflows(ctx, owner, repo, &github.ListOptions{PerPage: 1})
	if err != nil {
		return false, fmt.Errorf("listing workflows: %w", err)
	}
	return wfs.GetTotalCount() > 0, nil
}

// waitForChecks polls until at least one check exists for sha and every check
// has completed. Because several workflows and services report on the same
// push and can register a few seconds apart, "all completed" has to hold for
// two consecutive polls before the result is accepted. Until the first check
// appears it polls every appearInterval when that is shorter. onPoll, when not nil,
// receives the checks after every poll. circle, when not nil, also asks
// CircleCI.
func waitForChecks(ctx context.Context, client *github.Client, circle *circleCI, owner, repo, sha string, interval, appearTimeout time.Duration, hasWorkflows bool, onPoll func([]check)) ([]check, error) {
	start := time.Now()
	seen := map[string]string{} // check key -> last reported state
	settledOnce := false
	width := 30

	for {
		checks, err := listChecks(ctx, client, circle, owner, repo, sha)
		if err != nil && ctx.Err() == nil && transient(err) {
			// Keep the last state and try again on the next poll.
			printf("waitbuild: polling failed, retrying: %v\n", err)
			if err := sleep(ctx, interval); err != nil {
				return nil, err
			}
			continue
		}
		if err != nil {
			return nil, err
		}
		if onPoll != nil {
			onPoll(checks)
		}

		if len(checks) == 0 && time.Since(start) > appearTimeout {
			if !hasWorkflows {
				return nil, errNoCI
			}
			return nil, fmt.Errorf("%w for %s within %s (was the commit pushed?)", errNoChecks, sha, appearTimeout)
		}

		if w := nameWidth(checks); w > width {
			width = w
		}
		allDone := len(checks) > 0
		for _, c := range checks {
			if !c.done() {
				allDone = false
			}
			if state := c.state(); seen[c.key] != state {
				seen[c.key] = state
				printf("  %-*s %s\n", width, c.name, state)
			}
		}

		if allDone {
			if settledOnce {
				return checks, nil
			}
			settledOnce = true
		} else {
			settledOnce = false
		}

		wait := interval
		if len(checks) == 0 {
			wait = min(interval, appearInterval)
		}
		if err := sleep(ctx, wait); err != nil {
			return nil, err
		}
	}
}

// appearInterval is the poll interval while no check has appeared yet. The
// pre-push hook starts waitbuild before the push reaches GitHub, so the first
// poll finds nothing; polling more often until the first check appears shows
// the build in the menu bar app within seconds of the push.
const appearInterval = 2 * time.Second

// sleep waits for d, or returns an error when ctx expires first.
func sleep(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return fmt.Errorf("gave up waiting: %w", ctx.Err())
	case <-time.After(d):
		return nil
	}
}

// transient reports whether err is a network failure, such as a request
// timing out or a connection dropped while the machine slept, that the next
// poll will probably not run into.
func transient(err error) bool {
	var netErr net.Error
	return errors.As(err, &netErr) || errors.Is(err, io.ErrUnexpectedEOF)
}

// listChecks gathers everything GitHub knows about the commit's CI: Actions
// workflow runs, check runs from other GitHub Apps and commit statuses. With
// circle not nil, a CircleCI pipeline for the commit is reported per workflow
// instead of through what CircleCI posted to GitHub. The result is sorted by
// name.
func listChecks(ctx context.Context, client *github.Client, circle *circleCI, owner, repo, sha string) ([]check, error) {
	runs, err := listRuns(ctx, client, owner, repo, sha)
	if err != nil {
		return nil, err
	}
	checkRuns, err := listCheckRuns(ctx, client, owner, repo, sha)
	if err != nil {
		return nil, err
	}
	statuses, err := listStatuses(ctx, client, owner, repo, sha)
	if err != nil {
		return nil, err
	}

	circleChecks, found, err := circle.checks(ctx, sha)
	if err != nil {
		return nil, err
	}

	all := append(append(runs, checkRuns...), statuses...)
	if found {
		all = slices.DeleteFunc(all, check.fromCircleCI)
		all = append(all, circleChecks...)
	}
	sort.SliceStable(all, func(i, j int) bool { return all[i].name < all[j].name })
	return all, nil
}

// listRuns returns the GitHub Actions workflow runs for sha.
func listRuns(ctx context.Context, client *github.Client, owner, repo, sha string) ([]check, error) {
	var all []check
	opts := &github.ListWorkflowRunsOptions{
		HeadSHA:     sha,
		ListOptions: github.ListOptions{PerPage: 100},
	}
	for {
		runs, resp, err := client.Actions.ListRepositoryWorkflowRuns(ctx, owner, repo, opts)
		if err != nil {
			return nil, fmt.Errorf("listing workflow runs: %w", err)
		}
		for _, r := range runs.WorkflowRuns {
			all = append(all, check{
				key:        fmt.Sprintf("run:%d", r.GetID()),
				name:       r.GetName(),
				status:     r.GetStatus(),
				conclusion: r.GetConclusion(),
				url:        r.GetHTMLURL(),
			})
		}
		if resp.NextPage == 0 {
			break
		}
		opts.Page = resp.NextPage
	}
	return all, nil
}

// listCheckRuns returns the check runs for sha created by GitHub Apps other
// than GitHub Actions, whose runs listRuns already reports per workflow.
// A commit GitHub does not have yet has no check runs: the pre-push hook
// starts waitbuild before the push arrives, and while the workflow runs and
// statuses endpoints then answer with empty lists, this one answers 422.
func listCheckRuns(ctx context.Context, client *github.Client, owner, repo, sha string) ([]check, error) {
	var all []check
	opts := &github.ListCheckRunsOptions{ListOptions: github.ListOptions{PerPage: 100}}
	for {
		res, resp, err := client.Checks.ListCheckRunsForRef(ctx, owner, repo, sha, opts)
		if err != nil && commitNotFound(err) {
			return nil, nil
		}
		if err != nil {
			return nil, fmt.Errorf("listing check runs: %w", err)
		}
		for _, r := range res.CheckRuns {
			if r.GetApp().GetSlug() == actionsAppSlug {
				continue
			}
			all = append(all, check{
				key:        fmt.Sprintf("check:%d", r.GetID()),
				name:       r.GetName(),
				status:     r.GetStatus(),
				conclusion: r.GetConclusion(),
				url:        r.GetHTMLURL(),
				app:        r.GetApp().GetSlug(),
			})
		}
		if resp.NextPage == 0 {
			break
		}
		opts.Page = resp.NextPage
	}
	return all, nil
}

// listStatuses returns the commit statuses for sha, one per context (for
// example "ci/circleci: lint"). The combined status endpoint already reduces
// each context to its latest status. A status is "completed" unless pending,
// and its state (success, failure or error) doubles as the conclusion.
// Commit statuses have no cancelled state: CircleCI reports a canceled job as
// an error described as "Your CircleCI tests were canceled", so such a status
// gets the "cancelled" conclusion that check runs and workflow runs use.
func listStatuses(ctx context.Context, client *github.Client, owner, repo, sha string) ([]check, error) {
	var all []check
	opts := &github.ListOptions{PerPage: 100}
	for {
		combined, resp, err := client.Repositories.GetCombinedStatus(ctx, owner, repo, sha, opts)
		if err != nil {
			return nil, fmt.Errorf("listing commit statuses: %w", err)
		}
		for _, s := range combined.Statuses {
			c := check{
				key:    "status:" + s.GetContext(),
				name:   s.GetContext(),
				status: "pending",
				url:    s.GetTargetURL(),
			}
			if s.GetState() != "pending" {
				c.status = "completed"
				c.conclusion = s.GetState()
				if c.conclusion == "error" && canceledRE.MatchString(s.GetDescription()) {
					c.conclusion = "cancelled"
				}
			}
			all = append(all, c)
		}
		if resp.NextPage == 0 {
			break
		}
		opts.Page = resp.NextPage
	}
	return all, nil
}

// commitNotFound reports whether err is GitHub answering that the repository
// has no commit with the requested SHA ("422 No commit found for SHA").
func commitNotFound(err error) bool {
	var resp *github.ErrorResponse
	return errors.As(err, &resp) && resp.Response != nil &&
		resp.Response.StatusCode == http.StatusUnprocessableEntity &&
		strings.Contains(resp.Message, "No commit found")
}

// canceledRE matches the description of a commit status for a canceled job.
var canceledRE = regexp.MustCompile(`(?i)\bcancell?ed\b`)

var remoteRE = regexp.MustCompile(`github\.com[:/]([^/]+)/([^/]+?)(?:\.git)?/?$`)

func parseGitHubRemote(url string) (owner, repo string, err error) {
	m := remoteRE.FindStringSubmatch(strings.TrimSpace(url))
	if m == nil {
		return "", "", fmt.Errorf("origin %q is not a github.com remote", url)
	}
	return m[1], m[2], nil
}

func githubToken() (string, error) {
	for _, env := range []string{"GITHUB_TOKEN", "GH_TOKEN"} {
		if t := os.Getenv(env); t != "" {
			return t, nil
		}
	}
	out, err := exec.Command("gh", "auth", "token").Output()
	if err != nil {
		return "", errors.New("no GitHub token: set GITHUB_TOKEN or log in with `gh auth login`")
	}
	return strings.TrimSpace(string(out)), nil
}

// gitInfo describes the repository the current directory belongs to.
type gitInfo struct {
	sha    string // full hash of HEAD
	branch string // short branch name, or "HEAD" when detached
	remote string // first URL of the "origin" remote
}

// repoInfo opens the repository containing the working directory (searching
// parent directories like git does) and reads HEAD and the origin remote.
func repoInfo() (gitInfo, error) {
	repo, err := gogit.PlainOpenWithOptions(".", &gogit.PlainOpenOptions{
		DetectDotGit:          true,
		EnableDotGitCommonDir: true,
	})
	if err != nil {
		return gitInfo{}, fmt.Errorf("opening git repository: %w", err)
	}

	head, err := repo.Head()
	if err != nil {
		return gitInfo{}, fmt.Errorf("reading HEAD: %w", err)
	}
	info := gitInfo{sha: head.Hash().String(), branch: "HEAD"}
	if head.Name().IsBranch() {
		info.branch = head.Name().Short()
	}

	remote, err := repo.Remote("origin")
	if err != nil {
		return gitInfo{}, fmt.Errorf("reading remote origin: %w", err)
	}
	urls := remote.Config().URLs
	if len(urls) == 0 {
		return gitInfo{}, errors.New("remote origin has no URL")
	}
	info.remote = urls[0]
	return info, nil
}

// printPullRequest prints the URL of the pull request that contains sha
// (HEAD when empty). It fails when the commit has no pull request.
func printPullRequest(sha, repo string) error {
	var owner string
	if repo != "" {
		var err error
		if owner, repo, err = splitRepo(repo, sha); err != nil {
			return err
		}
	} else {
		info, err := repoInfo()
		if err != nil {
			return err
		}
		if sha == "" {
			sha = info.sha
		}
		if owner, repo, err = parseGitHubRemote(info.remote); err != nil {
			return err
		}
	}
	token, err := githubToken()
	if err != nil {
		return err
	}
	client, err := newGitHubClient(token)
	if err != nil {
		return fmt.Errorf("creating GitHub client: %w", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	url := pullRequestURL(ctx, client, owner, repo, sha)
	if url == "" {
		return fmt.Errorf("no pull request found for %s in %s/%s", sha[:min(10, len(sha))], owner, repo)
	}
	fmt.Println(url)
	return nil
}

// splitRepo splits the -repo flag ("owner/repo"), which requires -sha.
func splitRepo(full, sha string) (owner, repo string, err error) {
	owner, repo, ok := strings.Cut(full, "/")
	if !ok || owner == "" || repo == "" || strings.Contains(repo, "/") {
		return "", "", fmt.Errorf("-repo %q is not of the form owner/repo", full)
	}
	if sha == "" {
		return "", "", errors.New("-repo requires -sha")
	}
	return owner, repo, nil
}

// pullRequestURL returns the GitHub page of the pull request that contains
// sha, preferring an open one. It returns "" when there is no such pull
// request or the lookup fails; the notification then falls back to another
// page, so a lookup failure is never fatal.
func pullRequestURL(ctx context.Context, client *github.Client, owner, repo, sha string) string {
	url, _ := findPullRequest(ctx, client, owner, repo, sha)
	return url
}

// findPullRequest is pullRequestURL, but also returns the error of a failed
// lookup, to tell it apart from a commit without a pull request.
func findPullRequest(ctx context.Context, client *github.Client, owner, repo, sha string) (string, error) {
	prs, _, err := client.PullRequests.ListPullRequestsWithCommit(ctx, owner, repo, sha, &github.ListOptions{PerPage: 100})
	if err != nil || len(prs) == 0 {
		return "", err
	}
	for _, pr := range prs {
		if pr.GetState() == "open" && pr.GetHTMLURL() != "" {
			return pr.GetHTMLURL(), nil
		}
	}
	return prs[0].GetHTMLURL(), nil
}

// missingPullRequestURL returns createPullRequestURL for branch when no pull
// request contains sha, and "" otherwise or when the lookup fails.
func missingPullRequestURL(ctx context.Context, client *github.Client, owner, repo, sha, branch string) string {
	if prURL, err := findPullRequest(ctx, client, owner, repo, sha); err != nil || prURL != "" {
		return ""
	}
	return createPullRequestURL(ctx, client, owner, repo, branch)
}

// createPullRequestURL returns the GitHub page that creates a pull request
// for branch, or "" when there is nothing to create one from: the branch is
// unknown or the repository's default branch, or looking that up failed.
func createPullRequestURL(ctx context.Context, client *github.Client, owner, repo, branch string) string {
	if branch == "" || branch == "HEAD" {
		return ""
	}
	r, _, err := client.Repositories.Get(ctx, owner, repo)
	if err != nil || branch == r.GetDefaultBranch() {
		return ""
	}
	segments := strings.Split(branch, "/")
	for i, s := range segments {
		segments[i] = url.PathEscape(s)
	}
	return fmt.Sprintf("https://github.com/%s/%s/compare/%s?expand=1", owner, repo, strings.Join(segments, "/"))
}

// notifyURL picks the page a notification should open: the commit's pull
// request when it has one, otherwise the single failed check when there is
// exactly one, otherwise the commit's checks page on GitHub.
func notifyURL(prURL, owner, repo, sha string, checks []check) string {
	if prURL != "" {
		return prURL
	}
	var failed []check
	for _, c := range checks {
		if !c.ok() {
			failed = append(failed, c)
		}
	}
	if len(failed) == 1 && failed[0].url != "" {
		return failed[0].url
	}
	return fmt.Sprintf("https://github.com/%s/%s/commit/%s/checks", owner, repo, sha)
}

// testNotification sends a notification through the same path run uses and
// reports which tool delivered it, so the setup can be checked without a push.
func testNotification() error {
	url := "https://github.com/mbraak/waitbuild"
	switch desktopNotify("waitbuild test", "Click to open GitHub", url, iconFile(iconSuccess)) {
	case "terminal-notifier":
		fmt.Println("waitbuild: notification sent via terminal-notifier; clicking it opens", url)
	case "osascript":
		fmt.Println("waitbuild: notification sent via AppleScript (not clickable)")
		fmt.Println("waitbuild: install terminal-notifier (brew install terminal-notifier) and allow it in System Settings > Notifications to make notifications open GitHub")
	default:
		return errors.New("no notification tool found (terminal-notifier or osascript)")
	}
	return nil
}

// desktopNotify shows a macOS notification and returns the name of the tool
// that delivered it, or "" if none did. With terminal-notifier installed
// (brew install terminal-notifier) clicking the notification opens url and
// icon (a PNG path, may be "") is shown next to the text; otherwise it falls
// back to AppleScript, which cannot attach a click action or an image.
func desktopNotify(title, message, url, icon string) string {
	if tn, err := exec.LookPath("terminal-notifier"); err == nil {
		args := []string{"-title", title, "-message", message, "-group", "waitbuild"}
		if url != "" {
			args = append(args, "-open", url)
		}
		if icon != "" {
			args = append(args, "-contentImage", icon)
		}
		if exec.Command(tn, args...).Run() == nil {
			return "terminal-notifier"
		}
	}
	if _, err := exec.LookPath("osascript"); err != nil {
		return ""
	}
	script := fmt.Sprintf(`display notification %q with title %q`, message, title)
	if exec.Command("osascript", "-e", script).Run() != nil {
		return ""
	}
	return "osascript"
}

// icon is the kind of notification icon; its value is the icon's file name
// without extension.
type icon string

const (
	iconSuccess icon = "success" // green with a check mark
	iconFailure icon = "failure" // red with a cross
)

// iconFile returns the path of the notification icon of the given kind,
// rendering it into the user's cache directory the first time. It returns ""
// when the icon cannot be written, in which case the notification is shown
// without an image.
func iconFile(kind icon) string {
	dir, err := os.UserCacheDir()
	if err != nil {
		return ""
	}
	path := filepath.Join(dir, "waitbuild", string(kind)+".png")
	if _, err := os.Stat(path); err == nil {
		return path
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return ""
	}
	f, err := os.Create(path)
	if err != nil {
		return ""
	}
	if err := png.Encode(f, drawIcon(kind)); err != nil {
		f.Close()
		os.Remove(path)
		return ""
	}
	if err := f.Close(); err != nil {
		os.Remove(path)
		return ""
	}
	return path
}

// drawIcon renders a filled circle with a white mark: green with a check mark
// for success and red with a cross for failure.
func drawIcon(kind icon) *image.RGBA {
	const (
		size   = 128
		center = size / 2.0
		radius = size/2.0 - 2
		stroke = 7.0 // half the line width
	)
	var (
		fill    color.RGBA
		strokes [][4]float64
	)
	switch kind {
	case iconSuccess:
		fill = color.RGBA{0x2d, 0xa4, 0x4e, 0xff} // green
		strokes = [][4]float64{{34, 66, 56, 88}, {56, 88, 96, 44}}
	default:
		fill = color.RGBA{0xcf, 0x22, 0x2e, 0xff} // red
		strokes = [][4]float64{{42, 42, 86, 86}, {86, 42, 42, 86}}
	}
	img := image.NewRGBA(image.Rect(0, 0, size, size))
	for y := 0; y < size; y++ {
		for x := 0; x < size; x++ {
			px, py := float64(x)+0.5, float64(y)+0.5
			// Coverage 0..1 with a one-pixel soft edge, for anti-aliasing.
			cover := func(d float64) float64 { return math.Max(0, math.Min(1, 0.5-d)) }
			disc := cover(math.Hypot(px-center, py-center) - radius)
			if disc == 0 {
				continue
			}
			mark := 0.0
			for _, s := range strokes {
				mark = math.Max(mark, cover(distToSegment(px, py, s)-stroke))
			}
			c := blend(fill, color.RGBA{0xff, 0xff, 0xff, 0xff}, mark)
			c.A = uint8(math.Round(disc * 255))
			c.R = uint8(math.Round(float64(c.R) * disc))
			c.G = uint8(math.Round(float64(c.G) * disc))
			c.B = uint8(math.Round(float64(c.B) * disc))
			img.SetRGBA(x, y, c)
		}
	}
	return img
}

// distToSegment returns the distance from (px, py) to the segment s = {x1, y1, x2, y2}.
func distToSegment(px, py float64, s [4]float64) float64 {
	dx, dy := s[2]-s[0], s[3]-s[1]
	t := ((px-s[0])*dx + (py-s[1])*dy) / (dx*dx + dy*dy)
	t = math.Max(0, math.Min(1, t))
	return math.Hypot(px-(s[0]+t*dx), py-(s[1]+t*dy))
}

// blend mixes a and b, with t = 0 giving a and t = 1 giving b.
func blend(a, b color.RGBA, t float64) color.RGBA {
	mix := func(x, y uint8) uint8 { return uint8(math.Round(float64(x)*(1-t) + float64(y)*t)) }
	return color.RGBA{mix(a.R, b.R), mix(a.G, b.G), mix(a.B, b.B), 0xff}
}
