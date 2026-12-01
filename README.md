# agent-workspace

A personal control plane for AI coding agents (`claude`, `codex`) and shells on your own machines, used from a browser over Tailscale.

The design documents live in a separate repository (`the-colony-doc`). This repository holds the code:

- `backend/`: one Go module (`github.com/dhiwarya/the-colony/backend`) that builds the `agent-workspace` binary.
- `web-ui/`: the Vite, React and TypeScript web app (added by a later unit).

## Build and test

Requires Go 1.26. Builds and tests run on macOS; the Linux binary is cross-compiled.

```sh
make build        # bin/agent-workspace
make test         # all tests with -race; prints "rapid seed: <n>"
make test SEED=n  # replay property tests with a given seed
make vet fmt-check
make bench        # session-host benchmarks
make build-linux  # bin/linux-amd64/agent-workspace (static, for the T490)
make test-t490    # run the tests on the T490 over `ssh t490-agent` (no Go needed there)
```

CI (GitHub Actions) runs `make vet fmt-check test` on macOS and Linux for every push.

## Trying a session from Terminal

The developer commands are hidden from `--help`. See `bin/agent-workspace dev --help`.

```sh
bin/agent-workspace dev run --agent shell        # prints a session ID
bin/agent-workspace dev attach <id>              # Ctrl-\ detaches; the session keeps running
bin/agent-workspace dev ls
bin/agent-workspace dev kill <id>                # add --close to end it without the 30-minute linger
```

`--agent claude` and `--agent codex` start the agents with per-session hooks, using your existing logins.

Runtime files: `~/.agent-workspace/run/` (sockets, exit records) and `~/.agent-workspace/logs/`.
