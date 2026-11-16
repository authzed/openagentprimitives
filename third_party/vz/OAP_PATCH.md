# OAP local VZ binding patch

This is an exact source copy of `github.com/Code-Hex/vz/v3@v3.7.1` from
its Go module distribution, with the upstream LICENSE, module metadata, and
all original files preserved. The root module's version-specific relative
replacement selects this source for both the Desktop host and `apvmworker`.
No published fork or dependency upgrade is involved.

The sole production change is in `socket.go`: `newVirtioSocketConnection`
duplicates the borrowed native descriptor with `F_DUPFD_CLOEXEC` before
wrapping it in an owning `os.File`. Conversion closes only owned duplicates;
the native connection retains ownership of its original descriptor. No native
retain/release, configuration, or disk behavior changes are included.

Reviewed source SHA-256 identities:

- Upstream `socket.go`: `79327799bedb602a3f117fda033fff4bc0f0b8dcf19918d6ff7ff983e8435062`
- Patched `socket.go`: `99e1cde99c189a6f68c6ae9a65a2bd86756fe75b32d5a625288c0e262346e2c9`

`fd_regression_fixture.go` and `fd_regression_test.go` are opt-in Darwin
fixtures tagged `vzfdregression`. They exercise the real converter using a
small native owner, without creating a VM, and guard cleanup against descriptor
replacement. Run from the repository root on macOS with cgo and cached Go
dependencies:

```sh
GOPROXY=off GOTOOLCHAIN=local mage desktop:bindingTest
```

Equivalent focused command from this directory:

```sh
go test -p 2 -tags=vzfdregression -run '^TestFDRegression' -count=1 -timeout=30s -v .
```

Do not run the full upstream suite for this check: it includes VM/network tests.
Default build and packaging targets do not invoke this target. The bounded
regression checks original ownership on success and conversion error, the invalid
descriptor error path, communication after native disposal, and safe cleanup
when socket/file descriptor numbers are replaced. Direct duplicate leak counts,
close-on-exec assertions, peer raw-read robustness, descriptor exhaustion, and
concurrent native closure remain deferred. The fixture identity guard assumes
exclusive ownership after conversion; it is not an atomic concurrent-close API.
No VM/integration qualification or incident causality follows from these tests.
