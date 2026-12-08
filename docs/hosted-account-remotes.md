# Hosted remotes through the OV account

The desktop's built-in OV OAuth connection authorizes inference and connection to the account's hosted workspace. It uses one access/refresh-token pair. Browser SSO and manually configured remote-server cookie sessions remain supported.

## Control-plane contract

`POST https://openvibely.ai/oauth/token` returns the ordinary OAuth fields plus `account_id`, `scope: "inference workspaces:connect"`, and:

```json
{"workspace":{"id":"workspace-id","url":"https://alice.openvibely.ai","status":"ready"}}
```

`workspace` is explicitly `null` when the account has no available entitlement. Both initial exchange and refresh include this field. The desktop accepts workspace metadata only for the fixed OV token endpoint and accepts only HTTPS workspace origins under `openvibely.ai`.

`POST /oauth/revoke` accepts a form-encoded `token` (access or refresh token). It revokes that installation's token pair. OV holds the same database refresh lease used by inference while revoking and clearing local credentials, avoiding a race with refresh-token rotation.

The hosted gateway accepts the account bearer token on HTTPS requests and WebSocket upgrades. It validates its `workspaces:connect` permission, account ownership, subscription state, and workspace readiness. Guest and inference-only device credentials are rejected. Browser-cookie authorization is unchanged.

The workspace app independently verifies bearer requests using `POST /api/workspace-account` on its configured control origin. It sends the account token in `Authorization` and its existing instance agent credential in `X-OpenVibely-Workspace-Agent`. Hosted binds the result to that agent's instance and returns `subject`, `email`, `instance_id`, and `expires_at`. The app requires its own instance ID and an unexpired result, binds the verified identity to the existing hosted owner, and applies normal permissions. No forwarded identity header is trusted and no extra desktop credential is issued.

Token failures return 401, workspace access denial returns 403, and unavailable workspaces/control-plane failures return 503. Bearer requests do not receive browser-login redirects.

## Desktop lifecycle

Workspace metadata is saved with the provider configuration. A desktop-only reconciler runs at startup and every five seconds. It creates or updates a stable saved remote with `auth_type: "ov_account"`, workspace ID, local actor, and references to the existing account configuration/connection. It does not copy tokens into saved server records or session-cookie storage. Automatic Hosted entries have fixed names and icons and cannot be edited or deleted. Disconnect disables automatic reconnection; Reconnect re-enables the same saved server ID. Manual server controls are unchanged.

The remote HTTP client and both the live and computer-stream WebSocket dialers resolve current credentials at request/handshake time. Refresh is coordinated with inference using the existing refresh lease. The reconciler refreshes near expiry even if no workspace exists yet, so workspaces provisioned after sign-in are discovered on refresh.

Account sign-out revokes the token pair, closes the associated live and auxiliary sockets, clears credentials, and removes the automatic remote on reconciliation. Hosted live and computer sockets revalidate account access every fifteen seconds, including after external revocation. The desktop sends a `reauth` control message with the replacement access token on each existing live and computer socket. The workspace validates it and requires the same authenticated subject before changing the socket credential. Computer sockets consume these text control frames without forwarding them to the binary RFB stream. Hosted retains rotated workspace access tokens only until their original expiry, allowing delivery of the replacement without treating rotation as revocation. Revoking the installation invalidates current and retained tokens together. Expiry without renewal, invalid replacement credentials, and revocation still close sockets. Workspace status in token metadata does not gate connection attempts. The existing hub retry loop handles startup and temporary unavailability; the UI shows Starting/Connecting until the live socket receives its ready frame, then Connected even if token metadata is still stale. Work is never moved to another server automatically.

Deploy the matching Hosted and workspace-app changes before relying on automatic desktop connectivity. HTTP/TLS WebSocket tests exercise the code paths locally; a deployed Traefik smoke test is a separate operational check.
