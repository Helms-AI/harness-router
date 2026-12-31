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
