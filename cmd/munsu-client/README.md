# munsu-client

A Windows command-line client for a running macOS or Linux `munsu serve --lan`.
It reads activity and sends messages as a paired device, not as a bearer-token API user.
Reviews, approvals and stops stay in the browser workbench. It does not run seats or a watcher.

Verification target: cross-built, not run on Windows. Build from the repository root with Go:

```sh
GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go build -trimpath -o dist/munsu-client.exe ./cmd/munsu-client
```

Copy only the host's public `~/.munsu/tls/cert.pem` through a trusted channel, **never key.pem**.
Use the HTTPS origin printed by serve, not a pairing link. Only that certificate is trusted;
normal expiry and hostname checks still apply. Copy it again if the host rotates its certificate.

```powershell
.\munsu-client.exe https://192.0.2.1:7373 cert.pem activity
.\munsu-client.exe https://192.0.2.1:7373 cert.pem activity --follow
.\munsu-client.exe https://192.0.2.1:7373 cert.pem send fix.login/soldier-1 --dry-run
.\munsu-client.exe https://192.0.2.1:7373 cert.pem send fix.login/soldier-1
```

Every invocation needs a fresh five-minute code from the host's Devices page. Compare the
printed SHA-256 with serve **before** entering the code on stdin. Never pass it as an argument.
For send, the next input line is the message. A dry run checks that the host accepts the
route; it doesn't reserve a task run. Messages go to the named seat of the live task as on
`/send`. Acceptance is not delivery. Check the workbench before retrying an uncertain send.

Activity shows the workbench's latest page. Follow resumes at the last complete event's
cursor on reconnect; a reported gap stops the client rather than silently skipping history.
Ctrl-C or normal exit attempts to unpair the temporary device. No cookie is saved to disk.
On macOS a pseudo-terminal check showed that Ctrl-C and SIGINT at the hidden code prompt
restore echo and send nothing, and that a pasted code and message with LF, CR or CRLF endings
sends the whole message once. SIGTERM at that prompt leaves echo off; run `stty echo`. Windows
console behaviour is unverified.

After a crash or a failed logout, run `munsu device list` on the host and revoke the remaining
`munsu-client (temporary)` entry with `munsu device revoke <id>`.
