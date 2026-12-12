# Vendoring Harness Router

## Self-contained plugin

From the repository root run `make dist` using Go 1.23+ and Python 3.9+. The release script builds stripped CGO-free binaries for both architectures on macOS, Linux and Windows. Every target is pinned by SHA-256 in `vendor/checksums.json`. The extracted `dist/harness-router-bundle.tar.gz` contains all runtime files and six executables. Run its bootstrap to select the native executable and cache it at `~/.harness-router/bin/<target>/<digest>/`. To compile your source checkout directly, run `make build` and use `bin/harness-router`.

## Thin release wrapper

The marketplace plugin and the thin archive both use the versioned GitHub release in `vendor/release-url.txt`. For this private repository, sign in with GitHub CLI using an account with read access. The bootstrap downloads one executable and verifies its SHA-256 before caching it. It runs the executable's version command to verify it can start on the host and rechecks the digest before each reuse. Installation requires no Go toolchain.

To publish a new version:

1. Set the version in `package.json`, `.claude-plugin/plugin.json` and `.codex-plugin/plugin.json`. Point `vendor/release-url.txt` at `https://github.com/Helms-AI/harness-router/releases/download/v<version>`.
2. Run `make dist` with the Go toolchain named in `go.mod`. Commit the URL, the regenerated `vendor/checksums.json` and the regenerated `.mcp.json` together. The MCP manifest embeds the platform pins and the stdio launcher from `scripts/mcp-launch.cjs` so that both harnesses can launch in the project directory.
3. Change nothing under `adapters`, `assets`, `cmd`, `internal`, `references`, `scripts` or `skills`, or in `bundle.go`, `go.mod`, `go.sum` or `package.json`, before tagging. These files feed the binaries and the pins.
4. Push a `v<version>` tag on that commit. The release workflow rebuilds, fails if its pins differ from the committed ones, and publishes the six binaries, `checksums.json` and both archives.
5. If the workflow's rebuild differs, upload the six binaries and `checksums.json` from your `dist/release/` and both archives from `dist/` to the release by hand.
6. For a third-party marketplace, extract `dist/harness-router-thin.tar.gz` into the plugin directory and point the catalog at it. To use your own HTTPS mirror, supply `BASE_URL` when running `make thin` or set `HARNESS_ROUTER_RELEASE_BASE_URL` during installation. Every mirror must serve the bytes pinned in the wrapper.

Releases up to `harness-router-0.1.2` stay in `ryanhelms/marketplace`; installs pinned to them keep working.

## Pinned source submodule

Keep the wrapper's manifests, skill and scripts. Replace `vendor/release-url.txt` with a git submodule at `vendor/source`, initialized to an exact commit, and record the full commit ID using `git -C vendor/source rev-parse HEAD > vendor/source.commit`. The bootstrap checks the pin, archives the committed snapshot, and builds from that snapshot. Both this repository and the older marketplace layout, with the router in `plugins/harness-router`, are supported. Installers using this mode need Git, Go 1.23+ and an initialized submodule.

Source builds run with `GOWORK=off` and `-mod=readonly`. Here `vendor/` contains release metadata for the plugin; Go dependencies are pinned in `go.mod` and `go.sum`. `make test` and `make bench` apply the correct module settings to a standalone checkout.
