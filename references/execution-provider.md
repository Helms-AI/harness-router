# Injected execution authority

Harness Router can serve the experimental [execution-provider@0.1 contract](https://harness-spi.helms.ai/v0.1/contracts/execution-provider@0.1/0.1.0/contract.json) inside a protected Go host. The capability declaration describes the injected transport. Installation and setup do not register an executable, provision authority, enable a service or change invocation routing.

## Host responsibilities

Use a single trusted store on a local filesystem for all clients competing for the same limit. Give the host exclusive control of the private directory and its ancestors. Protect against replacement and rollback. SQLite serializes clients of this store only. Independent copies, network shares and disconnected replicas cannot coordinate ownership.

1. Provision a fresh private directory once with `execution.Initialize(dir)`. During normal startup call `execution.Open(dir, "harness-router-execution", authority)`. Stop if the store is missing or unavailable. Never recover by initializing a replacement.
2. Pass the resulting provider to `spi.WithInjectedProvider(execution.Contract, provider)` in a dedicated container. Bind exactly one authority and require a successful injected result with the expected provider ID, version and features. Close the provider on shutdown. Keep this path independent of ordinary invocation and discovery.
3. Supply a protected implementation of `execution.Authority`. Authorize each authenticated caller and operation against a live, independently resolved grant. Use unique run and reservation references per attempt and one stable limit reference across competing attempts. Keep the currency, ceiling, action, effect and enforceable maximum fixed. Exercise capacity and release only against the selected bindings. Attest a safe boundary only after the source is quiescent and completion has been excluded.
4. Implement `Apply` at a sink that atomically checks the current grant, expiration, owner, fence, action, unique effect identity and enforceable maximum. Deny any route that can bypass the fence or cannot enforce the charge. Only report success after the operation is durable. Implement `Verify` with an independent trust root to authenticate the exact action, full scope, owner and final charge on commit and every subsequent receipt read. Do not reenter the provider from authority callbacks.

The package ships no live sink or signing credentials. One reservation covers one effect and at most one transfer. The installation, project, mission, revision, assignment and attempt uniquely identify the ownership record. Replacing an account, run, checkpoint or grant cannot open another record for that attempt. Release fences the predecessor immediately. Claim consumes the exact release. Only an authenticated terminal charge frees excess liability. Each new attempt needs a fresh reservation. Duplicate writes return a conflict. On a lost reply, use read-only reconciliation. A pending effect stays pending and fully reserved after a crash or ambiguous response. There is no automatic retry, refund or timeout-based recovery.

## Offline verification

Run `make test` for the local race, restart, accounting and isolation checks. To include the [published 0.1.0 checks](https://harness-spi.helms.ai/v0.1/contracts/execution-provider@0.1/0.1.0/tck.json), set `EXECUTION_TCK` to a local copy of that file with SHA-256 `b60f3093d0374bc69ffc6d22af0bf37dee0b7c5f9eeb5c1be3d6583d34c1387c`. The Go tests use disposable directories and a synthetic authority. No registration or live endpoint is required.

## Private local host

The standalone `cmd/execution-host` command serves the injected provider on macOS and Linux. It does not change the router installation, start at login, listen on TCP or register a global binding. Run it in the foreground. Use one trusted, canonical absolute directory owned by the current user with permissions 0700. Choose a short unused socket path inside it.

```sh
go build -mod=readonly -o "$private_dir/execution-host" ./cmd/execution-host
"$private_dir/execution-host" --socket "$private_dir/authority.sock" --locked
```

Locked mode creates only the 0600 socket and its 0600 locator (the socket path plus `.json`). It can answer a health check but cannot open a ledger, reserve funds or invoke a sink. Stop with SIGTERM or SIGINT. The process removes its own socket and locator on graceful shutdown. An unexpected exit can leave files behind. Confirm that the previous process has stopped and the paths are still owned before manual recovery. Startup refuses to take over existing paths.

### Client exchange

Use one Unix stream connection per request. Each side sends one UTF-8 JSON object followed by LF and closes its write side. The receiver requires EOF. The exchange has a three-second deadline, a 16 KiB limit per direction including LF and a maximum depth of 12. The server obtains caller credentials from the kernel. The client must independently verify the socket and locator paths, ownership, permissions, server process identity and peer UID.

Read the locator fields `provider`, `contractVersion` and `deploymentId`. Pin provider `harness-router-execution`, version `0.1.0` and the 64-character lowercase hexadecimal deployment ID for the entire operation. Each process generates a new public deployment nonce. Never silently rebind an existing operation after restart.

Send exactly `spi` (`0.2`), `contract` (`execution-provider@0.1`), `deploymentId`, `id` (a fresh 32–64 character lowercase hexadecimal challenge), `op` and `params`. The special `spi.ping` request takes an empty object. Successful responses echo the locator fields, SPI version and request ID, with `ok` true and `result`. Health results contain `ready`, `reason` (`ready` or `locked`) and `deploymentId`. Readiness does not authorize an operation. Errors contain `ok` false and an `error` object with code, message and retryable false. Invalid framing or a mismatched deployment can close the connection without a response. After any ambiguous write, reconcile by contract request ID.

### Independent authority

Active mode requires an already trusted local authority that independently authenticates this service, binds the caller to a current grant, enforces the live fence and maximum at the sink, and verifies signed terminal evidence. Never take a profile from the workspace or from a request. Keep the service, its parent paths and the store within a trusted boundary. Same-user filesystem permissions alone cannot defend against compromise of that account.

Supply an owner-only 0600 JSON profile in a private directory. The exact case-sensitive fields are `Directory` (unused absolute ledger directory for first enrollment), `Socket` (the independent authority's 0600 Unix socket), `PID` (its pinned process ID), `Key` (its independently trusted Ed25519 public key, standard base64) and `Enrollment`. Enrollment has string fields `ID`, `IssuerID`, `InstallationID`, `ProjectID`, `MissionID`, `Revision`, `BudgetID`, `Currency` and integer `CeilingMicros`. Profile edits invalidate a running channel. After an authority restart, review its identity and update the PID before restarting the host.

- Provision once with `execution-host --initialize --profile "$profile"`. The authority must attest an unused allocation and enforce globally single-use enrollment. Lost acknowledgments require independent reconciliation. Never reissue an allocation to repair local state.
- Start with `execution-host --socket "$socket" --profile "$profile"`. The store must already exist and match the original enrollment and verifier key. The host refuses unavailable or changed authority.

The private authority protocol uses the same framing. Requests contain `Protocol` (`execution-authority@1`), independent random `ID`, `DeploymentID`, `DeadlineMillis`, `Enrollment`, `Caller` (kernel PID and client Challenge, zero and empty on enrollment), `Operation` and `Input`. The authority must verify the host and request deadline before handling the request. The response is an object with `Body` and base64 `Signature`. Body contains `ExpiresMillis` (Unix milliseconds no later than the request deadline) and `Value`. Sign the exact bytes of the protocol name, LF, request object, LF, and body object, without a trailing LF. Keys and signing stay with the separate authority.

| Operation | Input | Signed value |
| --- | --- | --- |
| enroll | Empty object | Active, Metered, Fenced and Fresh all true |
| status | Empty object | Active, Metered and Fenced true, Fresh false |
| authorize | Scope and Operation | The current Grant for the caller and operation |
| apply | Action | Applied true only after durable fenced settlement of the effect |
| verify | Action and EvidenceRef | Authenticated Commitment |

The typed objects in `internal/execution/authority.go` and `contract.go` define field names and nesting. Tests use ephemeral signing keys in isolated fixtures. The command contains no test issuer, credentials, fallback grants or default external authority.
