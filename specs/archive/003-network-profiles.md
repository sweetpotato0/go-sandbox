# Outbound HTTP and HTTPS by profile

An operator can grant exact destination host:port pairs to a command profile. The empty policy stays offline. Proxy-aware commands can fetch HTTP data or tunnel TLS through CONNECT. The host proxy checks every destination and dials only the permitted authority. Network policy belongs to the Runner profiles, shared by jobs and sessions; clients cannot expand it. Requests to explicitly authorized IPs and private service names are allowed.

Each connected command has a short-lived proxy and bounded concurrent connections. macOS Seatbelt permits connections to that proxy alone. Linux keeps its isolated network namespace; a small trusted launcher makes a listener on jail loopback available to the host proxy, without connecting the workload to the host network. Configuration or isolation failures must stop execution. Verify actual transfers, denials, cancellation, HTTP and library entry points, and publish runnable examples including a deterministic local fixture.

## Outcome

Go services can grant exact HTTP or CONNECT destinations through `Profile.Network.Allow`. The optional daemon uses the same policy for synchronous sessions and asynchronous jobs. Each connected command has separate proxy credentials and a limit of 16 simultaneous client connections. The proxy preserves HTTP streams, checks each new destination, and closes connections on cancellation. Host DNS search behavior is preserved, including absolute names with a trailing dot.

On macOS, the online Seatbelt policy permits a single process to use its assigned proxy port. The process can replace itself with exec. New child processes are denied so the port grant ends with the tracked process. Linux keeps a private network namespace and uses the statically linked sandbox-net helper to pass its loopback listener to the host. Online Linux commands may start child processes. The offline default works without the helper.

Ran the five importing-service examples (local GET, POST, denied destination, public HTTPS GET and download to the workspace) on macOS arm64 and Ubuntu arm64. Verified origin request counts, TLS verification, cancellation and both HTTP APIs using native sandboxes. macOS race tests covered 91.5% of root package statements. Linux root package coverage was 91.5% across namespace-capable and unprivileged permission tests. The HTTP adapter covered 91.1% on both systems. Verified a Linux amd64 cross-build and ran go vet on macOS and Linux targets. Linux production containers still need compatible namespace and cgroup permissions.
