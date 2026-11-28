# Agents guide

browse is a command that opens a page in headless Chrome, runs a few
actions, and writes a PNG. See `README.md` for the contract and the
reasons.

## Writing

Write every word in ASD-STE100 Simplified Technical English (STE):
Markdown docs, code comments, commit messages, change descriptions,
and replies in an agent conversation.
See <https://en.wikipedia.org/wiki/Simplified_Technical_English>.

STE is a controlled English for technical writing: one meaning per
word, one idea per sentence, and the actor named. It is not a house
style. It exists so every reader reads a sentence the same way. That
includes a tired reader, a reader in a second language, and an agent
that matches on words.

- One idea per sentence. Keep an instruction to 20 words and a
  description to 25.
- Active voice, present tense, and the actor named: say what acts,
  rather than writing "the shell is started".
- One word, one meaning. Keep a term the same everywhere rather than
  varying it for tone.
- Use the simple verb, not a noun made from it: "run the formatter",
  not "perform execution of the formatter".
- Cut what carries nothing: "simply", "just", "note that", "in order
  to".
- Put a warning or a limit before the step it applies to.
- STE limits a sentence, not a text. Keep each sentence short, but
  keep the sentence that defines a term or connects a cause to its
  effect.
- STE permits technical names. Name the page, the flag, or the
  function, not a vague noun such as "the snapshot".

Apply it to prose, not to code: an identifier, a command, and a quoted
error message stay as they are.

## Architecture

One `main` package at the repo root. Five files, one concern each:

- `shell.go` pins a `chrome-headless-shell` version and downloads it
  into the user cache on the first run. It knows nothing about the
  protocol.
- `cdp.go` starts the browser and speaks the DevTools Protocol over
  `--remote-debugging-pipe`. It knows message ids, sessions, and
  events. It knows no method by name.
- `page.go` is one tab: viewport, cookies, navigation, the
  action vocabulary, the screenshot, and the screencast. Every
  protocol method the tool uses is named here.
- `gif.go` encodes screencast frames as an animated GIF. It knows
  nothing about the protocol.
- `main.go` is the command line: flags, the environment, the output
  path, and the order of the run.

There is no browser library, and the README says why. Before adding a
dependency, count what it replaces. A new protocol method is a
`p.call` with a `map[string]any` and a small result struct; that is
the whole pattern.

Do not switch the default browser back to the installed Google Chrome.
The README's "The browser" section records what it does on macOS and
what was tried. A version bump of the shell is its own commit, with a
laptop run of `TestBrowse` in the description.

An action is a whole literal on the command line, parsed by
`parseActions` into a name and an argument. A new action is one case
in `parseActions`, one case in `run`, one line in `usage`, one line in
the README, and one assertion in `TestParseActions`.

## Runtime dependencies

Use Go by default for repository programs and helpers. Keep shell glue
to Bash and standard Unix tools. Lua is allowed for Neovim configuration.
Dan may use Lua with Rex later; that is not approval to adopt Rex or
expand Lua into other tools. Write new owned tools and scripts in Go.
Do not add Python or a Node-family runtime, including
Node.js, npm, npx, Bun, or Deno. Ask Dan before adding another language
or runtime outside this stack.

Prefer the Go standard library and code Dan owns. His own Neovim Lua
scripts and modules do not approve third-party Lua packages.
`require` loads a module and does not download it. Do not add LuaRocks
packages, Neovim plugins, or other third-party packages in any language
without Dan's approval. Keep existing approved dependencies unless a
separate change authorizes their removal.

This rule covers app code, build tools, tests, fixtures that execute,
CI, deploys, ops, backups, recovery, and one-time migration scripts.
Inline commands, heredocs, and remote SSH commands have the same rule.
A helper outside the repo must not hide a required runtime.

Check a tool's runtime requirements before adding it. A tool that needs
Python or Node still adds that dependency when another package installs
it. A native executable does not require its implementation language's
compiler or runtime merely because it was built in Rust, Zig, or C.
Do not add those toolchains without Dan's approval.

Browser JavaScript and TypeScript are distinct from a host JS runtime.
Use the existing native Go build tools, not npm or a new JS runtime.
Source text used only as parser input is not an executable dependency.

Report existing violations. Their presence does not approve new uses.
Do not replace deployed helpers or remove packages without an approved
change. Explain any proposed exception and wait for Dan's decision.

## Checks

Pin every tool a check runs. Declare it with
`go get -tool <pkg>@<version>`, so `go.mod` and `go.sum` hold its
version and checksum, and run it as `go tool <name>`. Do not run
`go run pkg@latest` or `go install pkg@latest` in a `Checkfile`, a
script, or CI. A moving version makes the same commit pass one week
and fail the next, and it runs new tool code nobody reviewed. A pinned
tool changes in a change, where the diff shows the update and CI runs
it. The sockeye runner fetches only the modules that `go.mod` and a
`tools.mod` name, and it runs each check with `GOPROXY=off`. So a
`go run pkg@version` fails there.

Keep the `tool` lines in `go.mod`, because no module requires browse.
A `go get -tool` can raise a requirement, and the build then links the
newer version. Keep the raise only when the tests pass and nothing
holds the old version on purpose. Otherwise, and in a library, put the
tools in a `tools.mod` and run them as
`go tool -modfile=tools.mod <name>`. The hml and uni repos show that
form.

Pin the tool, not its data. `govulncheck` reads the live vulnerability
database on every run, so the weekly scan still finds advisories
published after the commit. Never vendor or cache that data.

The root `Checkfile` is the list, and CI runs it on every push. Run
the same things before committing:

```sh
go tool goimports -local "$(go list -m)" -w .
go vet ./...
go test -trimpath -buildvcs=false -race -cover ./...
git ls-files -z '*.go' | xargs -0 gopls check -severity=hint
go tool deadcode -test ./...
dprint fmt
```

`goimports` and `dprint` write here, where CI runs `goimports -l` and
`dprint check`. Fix the formatting in the change.

`TestBrowse` drives the real browser and skips under `-short`, which
is how the `Checkfile` runs it. So CI proves the parsers and the
compile, and a laptop proves the browser. A change to `cdp.go`,
`page.go`, or `shell.go` needs a laptop run of the suite without
`-short`, and the change description says so.

## Threat model

Judge each security finding against this model. A finding needs a
named attacker from the list, a consequence, and a boundary.

The assets are the secrets in `BROWSE_COOKIE`, the files and the
environment of the user who runs `browse`, and the text on stderr. A
person or an agent reads that text and acts on it.

The attackers:

1. The page and every host it contacts: third-party scripts, images,
   frames, and redirect targets.
2. Text that an agent reads and that chooses the URL or the actions,
   such as a prompt injection in an issue.
3. A network peer on the path of the shell download, such as a plain
   HTTP proxy. TLS protects the bytes of the shell. It does not
   protect the text of an error.
4. A local account on a shared Linux host, against the README install
   steps.

Out of scope: an attacker who already runs commands as the user, a
Chrome renderer exploit, and the integrity of the shell download,
which the README section "The browser" explains.

## Security boundaries

A page, a redirect target, Chrome's stderr, and a download error are
untrusted input. `main` prints every error through `diagnostic`, which
escapes controls and bounds the whole line. Keep that the only place
that prints an error, and still cut each page string with `pageText`.
Bound page-sized data before it crosses the protocol, and bound what
Go holds of it: the frames of a recording and the encode time.
Escaping text does not make it a trusted instruction. Keep the real
cause of a timeout separate from text a page chooses.

Credentials need a destination rule. Test cookie delivery to the named
host and refusal at a different host, with a local redirect fixture.
Do not restore headers that Chrome sends to every request. Refuse a
non-HTTP entry URL before starting Chrome. State separately whether a
rule covers redirects and subresources; an entry check proves neither.

A privileged install uses a root-owned staging directory. A path check
alone does not prove ownership or stop a race. Use synthetic files to
test extraction and refusal; never read a real secret as a fixture.

Keep small boundary regressions on each push. A protocol, page, or
browser change still needs the real-browser run required below. Compare
repeated benchmarks before changing a security guard for speed. Bound
long fuzz and benchmark runs and give scheduled failures an owner.

## Tests

`main_test.go` holds two kinds of test:

- Unit tests of the parsers and the slug, which run everywhere.
- `TestBrowse`, which serves a page from `httptest`, records the cookie
  the browser sent, clicks, waits, types, and decodes the PNG. It
  also asserts the two failure messages a user reads most: an action
  with no match, and a server that is not there.

Assert on the message text where the message is the product. A user
of this tool is often an agent reading stderr, and the sentence is
what it acts on.

## Changes

Work happens on a sockeye change. `soc checkout` allocates one and
prints a worktree; `soc edit` sets its title and description before
the code. Push with `soc push --wait`, which waits for the checks. If `main` moved
ahead, run `soc sync` to rebase the change, then `soc push --force`. A
plain push after a sync stops and says so.

## Releases

sockeye is origin and holds no tags. Its merge mirrors `main` to
GitHub. croaky/laptop installs this command with
`go install github.com/croaky/browse@main` on each run of `laptop.sh`,
so a merge reaches the laptop on the next run with no other step.

Do not publish a version tag. No module requires this command in
`go.mod`, so a version names nothing that Go must resolve. A tag also
changes `@latest`: Go resolves it to the highest tag, not to `main`, so
one release with no tag leaves `@latest` on an old build. Docs name
`@main`, never `@latest`. Tags v0.1.0 through v0.2.2 come from earlier
releases. They stay, because the Go module proxy keeps each published
version. <https://dancroak.com/go/checks#my-commands> gives the rule
for each kind of repo.

## Commits

- Subject: `scope: imperative summary`, at most 72 characters, lowercase
  except proper nouns, no trailing period.
- The scope is what the change acts on: `cdp:`, `page:`, `cli:`, `gif:`.
  Not `browse:`, because every commit here is browse.
- Each repo also uses these scopes: `security:` for a fix to a security
  finding, `deps:` for a dependency or the Go version, `doc:` for the
  docs, `todo:` for a plan, and `ci:` for the Checkfile and its checks.
- A change that acts on more than one area takes the scope whose
  behavior changed. Write two scopes, with a comma between them, only
  when each one changed: `cli, page:`.
- The `merge:` line in the root `Checkfile` checks the change title at
  merge. It caps the text after the scope at 64 characters.
- Include _why_, not just _what_. Hard-wrap the body at 72.
- Write the subject for a teammate who has not read the code. Name the
  command, the flag, or the output, not a term the change makes up.
- Write the body as a change description (below). The first push of a
  branch with one commit copies the commit message to the change.
- Sign your work with a `Co-Authored-By` trailer at the end of the
  message, after a blank line. A trailer on the line after the subject
  becomes part of the subject.

## Change descriptions

sockeye squashes a change into one commit whose message is the
change's title and description (`soc edit`). Write the description as
that commit message.

Write for an engineer reading it a year from now. They know Go and
Git. They did not see your conversation, and they do not have the diff
open.

Put the most important fact first. A reader who stops after any
paragraph has the most important part so far. Use this order, and
leave out a part that does not apply:

1. The need. Name who uses what, what went wrong or was missing, and
   what the change does about it.
2. What a user sees now. Name the command, the flag, or the output.
   Say what stops happening and what a user does differently. If no
   user sees the change, say what it protects: a test, a release, or a
   cost.
3. How it works. Name each part at its first mention, with its
   kind: "the `parseCookies` Go function", "the `lint` check".
   Give the cause of a bug or the rule a feature applies, and the
   numbers that size the effect.
4. Next steps: a command to run, a follow-up plan by its path, or a
   known gap.

Most changes fit in three to five short paragraphs. To keep a
description short and clear:

- Define a project term at its first use, or use a plainer word.
- Leave out file lists, line counts, and code sizes. The diff shows
  them.
- Leave out what a reader of `main` cannot use: options you did not
  take, each edge case the tests cover, and "tests pass". Put a design
  argument in a code comment or a plan, and give its path.
- Use plain paragraphs. Git strips a `#` line as a comment, so a
  Markdown header disappears.
- Hard-wrap at 72 columns, except a trailer (below). Don't
  backslash-escape backticks. Use a quoted heredoc such as `<<'EOF'`
  with `soc edit`.
- Keep `Co-Authored-By` on the commits, not in the description. The
  merge collects `Co-Authored-By` from the commits it squashes.

## Trailers

End the change description with one block of trailers, with no blank
line between them. Keep each trailer on one line, even past 72
columns.

- `Requested-by: name, channel, thread or subject, date` records who
  asked for the work, when somebody other than the author asked.
- `Reported-by: Claude Security at claude.ai/security` credits a
  finding from the Claude Security scanner.
- `Fixes:` names each Claude Security finding the change fixes
  (`Fixes: find_01... and find_02...`), or each production error group
  (`Fixes: ERR-1F`). Do not write `Fixes: CWE-...`. A CWE names a
  category, not a finding.
- Do not type `Co-Authored-By`, `Reviewed-by`, or `Signed-off-by` in
  the description. The merge derives them from the commits and the
  comments.

The squash merge writes the description to `main`, not the commit
messages. The first push of a branch with one commit copies its
trailers to the description, except the ones the merge derives. A
later `soc edit` writes only what it reads, so keep the trailers in
it:

    git --no-pager log -1 --format=%B | sed '/^Co-Authored-By:/d' | soc edit

Before the merge, read the description in `soc show` and confirm that
it ends with the trailers.
