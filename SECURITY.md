# Security

Tier: single-user local tool.

`browse` runs on a developer workstation or CI runner, opens a URL in
headless Chrome, runs caller-supplied actions, and writes a PNG or GIF.

## Assets

1. Secrets in `BROWSE_COOKIE`.
2. Files and environment of the user who runs `browse`.
3. Diagnostic text on stderr, which a person or an agent reads and acts
   on.

## Adversaries

1. The target page and every host it contacts: third-party scripts,
   images, frames, and redirect targets.
2. Text that an agent reads and that chooses the URL or the actions,
   such as a prompt injection in an issue.
3. A network peer on the path of the `chrome-headless-shell` download,
   such as a plain HTTP proxy. TLS protects the bytes of the shell, not
   untrusted error text.
4. A local account on a shared Linux host, against the README install
   steps.

## Cookie destination

Adversary 2 can choose the URL. So the URL does not choose who receives
`BROWSE_COOKIE`: only a loopback host does, or a host that
`BROWSE_COOKIE_HOSTS` names. This rule covers the entry URL. Chrome's
cookie rules cover redirects and subresources: the cookie is host-only,
`SameSite=Strict`, and `Secure` for `https`. The port is not part of
the scope.

## Accepted risks

Resolve scanner findings in these areas as `accepted_risk` instead of
adding defensive code:

- **Local user compromise**: An attacker who already runs commands as
  the user owns the process, environment, and output paths.
- **Caller-supplied output paths and environment**: `browse` writes to
  the `-out` path and reads environment variables chosen by the caller.
  Symlink or TOCTOU guards on the caller's own output directory are out
  of scope.
- **Chrome renderer exploits**: Browser sandbox and V8 renderer bugs
  belong to upstream Chrome, not `browse`.
- **Headless shell download integrity**: `shell.go` downloads a pinned
  version over TLS; README "The browser" records that boundary.
