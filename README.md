# waitbuild

Waits until every check GitHub reports for a commit has finished and prints
the results. It covers GitHub Actions workflow runs, check runs from other
GitHub Apps (SonarCloud, Aikido, ...) and commit statuses from services such
as CircleCI (`ci/circleci: <job>`). Built on
[go-github](https://github.com/google/go-github).

## Run on `git push`

Git has no post-push hook, so a repository's pre-push hook (for example
`tree-element/.githooks/pre-push`) starts waitbuild in the background for each
pushed branch. The push is not delayed;
waitbuild waits for the checks of the pushed commit to appear, then
prints a per-check status to the terminal and shows a macOS notification.

Install the binary once, somewhere on your PATH:

```sh
cd ~/waitbuild && rm -f ~/.local/bin/waitbuild && go build -o ~/.local/bin/waitbuild .
```

Or build and install all commands (`waitbuild`, `waitbuild-menubar` and
`waitbuild-tui`) with `./install.sh`. It installs into `~/.local/bin`
(override with `BIN=...`) and restarts the menu bar app's LaunchAgent, if any.

The `rm -f` matters when rebuilding: overwriting a binary in place keeps its
file, for which macOS has cached the old code signature, and it then refuses
to start the new binary (a LaunchAgent fails with `OS_REASON_CODESIGNING`).
The install commands below delete the old binary first for the same reason.

Optionally install [terminal-notifier](https://github.com/julienXX/terminal-notifier)
so that the notification shows a green check mark or a red cross for the build
result, and clicking it opens GitHub: the commit's pull request when it has
one, otherwise the failed run when exactly one failed, otherwise the commit's
checks page. The icons are rendered once into `~/Library/Caches/waitbuild`.
Without terminal-notifier the notification is shown via AppleScript, without an
icon and not clickable.

```sh
brew install terminal-notifier
waitbuild -test-notify   # sends a test notification and reports which tool delivered it
```

Then enable the hook in each clone that has one:

```sh
git config core.hooksPath .githooks
```

Set `WAITBUILD_OUT=/path/to/log` to send the hook's output to a file instead of the terminal.

Requires a GitHub token: `GITHUB_TOKEN`, `GH_TOKEN`, or a `gh auth login` session.

### CircleCI

CircleCI reports to GitHub only once it has started jobs. When CircleCI is
slow to set up a pipeline, GitHub can list nothing but checks that finish
quickly, and the build looks finished while CircleCI has not started yet.
With a CircleCI API token, waitbuild asks CircleCI directly: it keeps waiting
while the commit's pipeline is being set up or has yet to start its
workflows (for up to 30 minutes), and reports each workflow as a
check (`circleci: <workflow>`) in place of the `ci/circleci: <job>` statuses.
A workflow on hold for an approval counts as finished.

The token is read from `CIRCLE_TOKEN` or `CIRCLECI_TOKEN`, from a `token:`
line in `~/.config/circleci/config.yml` or `~/.circleci/cli.yml`, or else from
the macOS keychain, where the current CircleCI CLI keeps the token saved with
`circleci setup` (service `com.circleci.cli:<host>`). So once the CircleCI CLI
is set up, nothing else is needed. Without a token, waitbuild relies on what
CircleCI posts to GitHub.

## Run by hand

```sh
waitbuild                 # build of HEAD
waitbuild -sha <commit>   # build of a specific commit
waitbuild -pr             # print the URL of the pull request for HEAD
waitbuild -pr -repo owner/repo -sha <commit>  # ... for a commit in another repository
waitbuild -quiet -notify  # print nothing; report via notification and exit code
waitbuild -help           # all flags
```

`-pr` prints the pull request that contains the commit (an open one when there
are several) and exits with 1 when there is none.

`-quiet` suppresses all output on stdout, as well as the message for a failed
build; other errors are still written to stderr. A cancelled build never prints
a message or shows a notification (it still exits with 1).

Exit code 0 when every check succeeded (or was skipped), 1 otherwise. A commit
status in state `failure` or `error` counts as a failed check.

A repository without GitHub Actions workflows is fine: waitbuild then waits for
commit statuses and check runs only. When nothing at all is reported within
`-appear-timeout` (3 minutes by default) it gives up. That is only reported as
an error when GitHub does not have the commit (was it pushed?), and even then
the build is removed from the menu bar app: the pre-push hook starts waitbuild
before the remote can reject the push. Otherwise the
repository has no CI, or its workflows do not run for this push, for example
because they only run for pull requests or on pushes to `master`: waitbuild
exits with 0 and the build is not shown in the menu bar app. The exception is a
commit on a branch other than the default branch that is in no pull request:
it is shown as ⚪ (no checks) with "Create pull request", since creating one may
start the workflows. The menu bar app shows a build as pending (⏳) right after
the push, until its first check appears or waitbuild gives up; a push without
CI is then removed again. Until the first check appears waitbuild polls every 2
seconds instead of every `-interval`, so the checks show up shortly after they
start.

## Menu bar app

`waitbuild-menubar` shows the builds waitbuild is waiting for in the macOS menu
bar: ⏳ with the number of running builds, or ✅ / ❌ / 🚫 (cancelled) for the
most recent result. Each build has a submenu with its checks, and clicking a
check opens it on GitHub. "Open on GitHub" opens the commit's pull request:
the app looks it up with `waitbuild -pr` when you click, so this also works
while the build runs and for a pull request created after it finished. Without
a pull request, or when the lookup fails or takes longer than 5 seconds, it
opens the page waitbuild recorded (usually the commit's checks). Finished builds stay listed until you dismiss them, use
"Clear finished", or they are older than `-keep` (24 hours by default). A
running build has "Stop and dismiss" instead: it stops the waitbuild process
that waits for the build, so you get no notification for it, and removes the
build from the menu. The build itself keeps running on GitHub.

When a build's commit is in no pull request and its branch is not the
repository's default branch, the submenu has "Create pull request", which opens
GitHub's page for opening one. waitbuild checks this right after the push, so
the item is there while the build is pending or running (also when the
workflows only run for pull requests and no check appears), and again when the
build finishes.
A build without checks (⚪) is checked once a minute like a failed one (see
below), so it shows as running as soon as the pull request starts the
workflows. Otherwise, once the build finished, the item stays until the build
is dismissed, even when a pull request is created elsewhere afterwards.
Clicking it then opens that pull request instead: like "Open on GitHub", it
looks up the commit's pull request first.

Every waitbuild process records its build in a JSON file in
`~/Library/Caches/waitbuild/watches` (override with `WAITBUILD_STATE_DIR`).
The menu bar app reads these files, so it shows builds started from any
terminal or git hook, and builds started before the app was launched.

A build that failed can be rerun on GitHub. Once a minute (`-rerun-interval`)
the app runs `waitbuild -if-rerun` for every build that failed, gave up, was
stopped or had no checks, unless a newer build of the same branch was started.
That call exits right away while the build is unchanged. When a
check is queued or running again, or every check now succeeds because the
rerun already finished, it waits for the build like any other waitbuild
process: the menu shows the new result and you get a notification. A check
that was still unfinished when waitbuild gave up does not count as running
again: some checks of external apps never complete. The app looks for `waitbuild` next to its own
binary, then on `PATH` (override with `-waitbuild`); it is used for the pull
request lookup too. The app itself makes no GitHub API calls.

```sh
cd ~/waitbuild && rm -f ~/.local/bin/waitbuild-menubar && go build -o ~/.local/bin/waitbuild-menubar ./cmd/waitbuild-menubar
waitbuild-menubar &
```

To start it at login, install a LaunchAgent. This writes the plist with your
home directory filled in and loads it:

```sh
cat > ~/Library/LaunchAgents/com.github.mbraak.waitbuild-menubar.plist <<EOF
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>Label</key>
  <string>com.github.mbraak.waitbuild-menubar</string>
  <key>ProgramArguments</key>
  <array>
    <string>$HOME/.local/bin/waitbuild-menubar</string>
  </array>
  <key>EnvironmentVariables</key>
  <dict>
    <!-- lets waitbuild find gh for the GitHub token when checking for reruns -->
    <key>PATH</key>
    <string>/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin</string>
  </dict>
  <key>RunAtLoad</key>
  <true/>
</dict>
</plist>
EOF
launchctl bootstrap gui/$(id -u) ~/Library/LaunchAgents/com.github.mbraak.waitbuild-menubar.plist
```

Check that it is running with
`launchctl print gui/$(id -u)/com.github.mbraak.waitbuild-menubar`. After
changing the plist, run
`launchctl bootout gui/$(id -u) ~/Library/LaunchAgents/com.github.mbraak.waitbuild-menubar.plist`
and bootstrap it again.

## Terminal UI

`waitbuild-tui` shows the same builds as the menu bar app, in the terminal. It
reads the same watch files, so it works alongside the menu bar app or instead
of it, and on systems without a menu bar.

```sh
cd ~/waitbuild && rm -f ~/.local/bin/waitbuild-tui && go build -o ~/.local/bin/waitbuild-tui ./cmd/waitbuild-tui
waitbuild-tui
```

Running builds are expanded to show their checks. Keys: ↑/↓ (or j/k) to move,
enter to expand a build or open a check on GitHub, ←/→ to collapse or expand,
`o` to open the selected build or check, `d` to dismiss a build, `c` to clear
every finished build, `q` to quit. On a running build `d` asks first: pressing
it again stops the waitbuild process that waits for the build, as "Stop and
dismiss" does in the menu bar app. Finished builds older than `-keep`
(24 hours by default) are removed, as in the menu bar app.

Unlike the menu bar app it does not check failed builds for a rerun on GitHub,
so it makes no GitHub API calls and starts no waitbuild processes. A rerun
shows up only when a waitbuild process watches it, for example after a push.

## License

MIT. See [LICENSE](LICENSE).
