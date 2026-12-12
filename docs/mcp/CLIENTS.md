# Finder MCP 客戶端相容性

0.10.0 支援兩個 MCP 執行版本。新增 **Streamable HTTP** 伺服器，網址使用 Finder Web「MCP 連接」顯示的完整 HTTPS 網址，例如 `https://finder.example.com/mcp`。選擇 [OAuth](OAUTH.md) 或[個人 Token](TOKEN.md) 完成授權。

每次向 `/mcp` 發送 POST 時，使用 `Authorization: Bearer <token>`、`Content-Type: application/json` 及 `Accept: application/json, text/event-stream`。每次傳送一個 JSON-RPC 物件。Finder 不接受批次陣列，亦毋須保存 `Mcp-Session-Id`。

## 2025-11-25 握手

1. POST `initialize`。`params` 內提供 `protocolVersion`、`capabilities` 和包含 `name`、`version` 的 `clientInfo`。若有 `MCP-Protocol-Version` 標頭，須與提議的版本一致。
2. 核對伺服器回傳的 `protocolVersion`。較舊的客戶端可在握手時提議其他版本，Finder 會回覆 `2025-11-25`。只支援 `2025-03-26` 或 `2025-06-18` 的客戶端須先更新。
3. 後續每次 POST 都帶 `MCP-Protocol-Version: 2025-11-25`。先發送不含 `id` 的 `notifications/initialized`，確認收到空的 HTTP `202`，然後呼叫 `tools/list`。

## 2026-07-28 請求

可直接呼叫 `server/discover` 查看版本及能力。每次 POST 同時提供 `MCP-Protocol-Version: 2026-07-28` 及與 JSON-RPC 方法相同的 `Mcp-Method`。`tools/call` 另帶 `Mcp-Name`，值為 `params.name`。`resources/read` 的 `Mcp-Name` 則填 `params.uri`。

以下為 `Mcp-Method: tools/call` 及 `Mcp-Name: list_sources` 的唯讀範例。每次請求的 `params._meta` 都須包含協定版本及客戶端能力物件。

```json
{
  "jsonrpc": "2.0",
  "id": "sources-1",
  "method": "tools/call",
  "params": {
    "_meta": {
      "io.modelcontextprotocol/protocolVersion": "2026-07-28",
      "io.modelcontextprotocol/clientCapabilities": {}
    },
    "name": "list_sources",
    "arguments": {}
  }
}
```

## 檢查連接

兩個版本均可呼叫 `ping`、`tools/list`、`tools/call`、`resources/list`、`resources/templates/list` 及 `resources/read`。先用 `list_sources` 確認可見來源，再用 `read_file` 讀取測試檔案。二進位檔案可按結果的 `resource_uri` 呼叫 `resources/read`。

| 回應 | 檢查項目 |
| --- | --- |
| `400` | 協定版本、方法、標頭與 `_meta` 是否一致，請求是否只有一個物件 |
| `401` | Bearer 憑證是否有效，按 `WWW-Authenticate` 的 `resource_metadata` 重新探索 |
| `403` | 所需的操作範圍、來源及路徑權限 |
| `405` | `/mcp` 使用 POST，GET 和 DELETE 不適用 |
| `406` 或 `415` | `Accept` 須容許 JSON，`Content-Type` 須為 `application/json` |

[伺服器設定](SETUP.md) · [背景工作](JOBS.md) · [進度及訂閱](EVENTS.md)
