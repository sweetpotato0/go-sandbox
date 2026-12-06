# Embedded command execution

A service creates one Runner and calls Run with an authorized existing workspace, an operator-defined command profile, a context, and output writers. Concurrent calls share a bounded FIFO queue. Defaults allow one active job, four waiting, two minutes and one mebibyte combined output. Cancelling or closing must wake waiting callers. A task timeout starts on admission. The caller context also covers queue time. Close rejects fresh work and cancels and waits for active work.

Processes have an explicit environment and use private scratch plus the caller's workspace. A profile fixes an absolute program, its arguments and allowed read paths. Sandboxes have no outbound network. Platform isolation is mandatory, failure is reported. The Linux implementation uses nsjail with namespaces and optional cgroup v2 quotas; macOS uses Seatbelt. Strict resource limits unsupported by a platform fail at construction. Output excess is drained and marked truncated. Command exit codes are returned as results and infrastructure errors as errors.

An optional HTTP adapter runs the same Runner, authorizes requests and resolves workspace IDs from server configuration. The local module must also be usable by a separate Go service with no server or database. Verify shared runner behavior and native command execution, record which platforms were exercised.
