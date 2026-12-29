# Repository Guidelines

## Project Structure

`main.go` loads configuration, wires services together, and embeds the `web/` directory. The single-page interface, styles, and scripts live in `web/index.html`. Restart `go run .` or rebuild the binary after editing web assets.

Keep application logic in `internal/`. Start with `server/` for HTTP handlers and track resolution, `library/` for local music and streaming, and `source/netease/` for online music. Speaker sessions live in `mina/`, playback coordination in `arbiter/`, and voice parsing and polling in `voice/`.

## Build and Local Development

Use Go 1.24 or later. Run these commands from the repository root.

- `go run .` starts the service locally.
- `go build -o /tmp/xiaoai-music .` builds a standalone executable without changing the tracked `bin/xiaoai-music`.
- `go vet ./...` checks all packages for common Go mistakes.

Use `config.example.json` as a reference for exported `XM_*` environment variables. For speaker playback, set `XM_PUBLIC_BASE` to a URL the speaker can reach, such as `http://192.168.3.18:58093`. Keep local music and session data under the ignored `data/` directory. Never commit credentials or session files.

## Coding Style

Run `gofmt -w` on changed Go files. Use tabs for Go indentation, lowercase package names, and mixed-case identifiers. Preserve initialisms such as `HTTP` and `UUID`. Follow the existing two-space indentation in embedded CSS.

## Testing

Run `go test ./...` for the full suite and `go test -race ./...` when changing concurrent playback or polling. Place standard-library `testing` tests beside the implementation in `*_test.go` files. Name tests after observable behavior, as in `TestResolveLocalPreferred`. Use speaker stubs and `httptest` to exercise handlers without live devices. No minimum coverage threshold is configured.

## Commits and Pull Requests

Follow the history’s `type(scope): summary` format, for example `fix(server): preserve volume during playback`. Include a task reference when applicable. In pull requests, describe the behavior change, link relevant issues, and list verification commands. Include screenshots for visible UI changes and flag any device-dependent behavior you could not verify.
