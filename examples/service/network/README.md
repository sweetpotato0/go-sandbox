# Network requests from an embedded Go service

From `examples/service`, run one example at a time. The program creates a private session, runs one operator-configured curl profile, and removes its workspace on exit. Install `/usr/bin/curl` and the platform runtime prerequisites listed in the repository README. On Linux, build the trusted helper from the repository root with `CGO_ENABLED=0 go install ./cmd/sandbox-net` and include its installation directory in the service process’s trusted `PATH`.

| Command | What you can observe |
| --- | --- |
| `go run ./network local-get` | A local HTTP fixture receives one GET and returns its response through command stdout. |
| `go run ./network local-post` | The fixture reads the posted body and echoes it back. |
| `go run ./network denied` | The command requests a different origin from the one granted. It reports HTTP 403 and the target receives zero requests. |
| `go run ./network https-get` | Curl verifies the certificate for `example.com` and returns its HTML through stdout. |
| `go run ./network https-download` | Curl saves HTML inside the workspace. The service reads the completed file through `Session.ReadFile`. |

The first three commands work offline. The HTTPS examples require internet connectivity and a system PEM CA bundle. The code sets a 12-second curl timeout, a 15-second execution limit and a 64 KiB output limit. Each destination is an exact host and port. The service chooses the argument list as well as the destination. Use `--noproxy ''` when testing curl against loopback so the request follows the profile's proxy settings.
