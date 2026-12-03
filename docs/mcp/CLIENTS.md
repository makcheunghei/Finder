# Finder MCP 客戶端

在客戶端新增 **Streamable HTTP** 伺服器，填入 Finder Web「MCP 連接」頁顯示的 HTTPS 網址，例如 `https://finder.example.com/mcp`。客戶端可透過瀏覽器完成 Finder OAuth 授權，或在支援 Bearer token 設定的客戶端使用 Finder 個人 Token。每次 POST 都須帶上 `Authorization: Bearer …`。工具同檔案存取沿用該憑證的操作範圍，以及 Finder 帳戶當前的來源和路徑權限。 [設定 Finder MCP](SETUP.md) · [OAuth](OAUTH.md) · [個人 Token](TOKEN.md)

| 客戶端或協定 | 連線方式及支援範圍 |
| --- | --- |
| 官方 MCP TypeScript SDK `@modelcontextprotocol/sdk` 1.32.2 | `StreamableHTTPClientTransport` 協商 `2025-11-25`。可用 OAuth 授權，或透過 `requestInit.headers.Authorization` 設定 Finder 個人 Token。 |
| 其他 `2025-11-25` 或 `2025-06-18` 客戶端 | `initialize`、`notifications/initialized`、工具及資源 API。後續請求須送出協商所得的 `MCP-Protocol-Version`。 |
| `2025-03-26` 客戶端 | 同一套握手、工具及資源 API。後續 POST 可省略版本 header，JSON-RPC 批次每次最多 32 個訊息。工具輸出以 `content` 提供，二進位檔案的工具結果以文字提供資源 URI。 |
| `2026-07-28` 客戶端 | 使用 `server/discover` 或直接呼叫所需方法。每次請求都使用該版本規定的 headers 及 `params._meta`。 |

官方 TypeScript SDK 已在本機 HTTPS 的根路徑及 `/finder/` 掛載通過 OAuth 探索、瀏覽器同意、工具清單及讀檔驗收。個人 Token 同 OAuth 各自撤銷後，以原已連線客戶端再呼叫工具均回傳 HTTP `401`。 [MCP TypeScript SDK](https://github.com/modelcontextprotocol/typescript-sdk)

## 舊版 Streamable HTTP 握手

1. 向 `/mcp` POST JSON-RPC `initialize`，在 `params` 送出 `protocolVersion`、`capabilities` 同 `clientInfo`，HTTP headers 使用 `Content-Type: application/json` 同 `Accept: application/json, text/event-stream`。Finder 回傳選用的版本、伺服器資料同功能清單。若要求的版本不屬於已支援的握手版本，Finder 會回傳 `2025-11-25`，由客戶端決定是否繼續。
2. 用協商所得的版本 POST `notifications/initialized`，省略 JSON-RPC `id`。Finder 回傳 `202 Accepted`，body 為空。
3. 可呼叫 `ping`、`tools/list`、`tools/call`、`resources/list`、`resources/templates/list` 同 `resources/read`。例如先呼叫 `tools/list`，再用已授權來源內的檔案試行 `read_file`。二進位檔案可按工具回傳的 URI 呼叫 `resources/read`。

Finder 採用無狀態握手，毋須儲存 `Mcp-Session-Id`。`/mcp` 的 GET 同 DELETE 回傳 `405 Method Not Allowed`。舊版客戶端可在單次工具呼叫接收 SSE 進度，並以 `get_job_status` 輪詢 Finder 背景工作。 [2025-11-25 握手規格](https://modelcontextprotocol.io/specification/2025-11-25/basic/lifecycle) · [2025-11-25 傳輸規格](https://modelcontextprotocol.io/specification/2025-11-25/basic/transports) · [2025-03-26 傳輸規格](https://modelcontextprotocol.io/specification/2025-03-26/basic/transports) · [進度及訂閱](EVENTS.md) · [背景工作](JOBS.md)

OAuth 客戶端可按 `401 WWW-Authenticate` 的 `resource_metadata` 探索 Finder 授權端點。收到 `403 insufficient_scope` 時，查閱 challenge 內的 `scope` 再調整 Finder 授權。管理頁撤銷憑證後，持有該憑證的連線重新發出 POST 時須重新授權。 [Finder OAuth 授權](OAUTH.md)
