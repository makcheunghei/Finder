# Finder MCP 串流事件

Finder 以同一個 `/mcp` 端點處理工具呼叫同事件訂閱。支援 SSE 嘅 client 喺 POST 帶上 `Accept: application/json, text/event-stream`，以及嗰個版本所需嘅 MCP headers 同 Bearer。 [Streamable HTTP](https://modelcontextprotocol.io/specification/2026-07-28/basic/transports/streamable-http)

## 跟進單次工具呼叫

喺 `tools/call` 嘅 `params._meta.progressToken` 提供字串或整數。同時處理多個請求時，每個活躍請求使用獨立 token。Finder 可在工具開始執行時發出 `notifications/progress`，並原樣帶回 token。最終 JSON-RPC 回應沿用請求 `id`，送出後關閉串流。重播已儲存嘅結果時，串流可以只包含最終回應。 [Progress](https://modelcontextprotocol.io/specification/2026-07-28/basic/patterns/progress)

只接受 JSON、未提供 token，或者串流名額已滿時，工具可以直接回傳 JSON。早期 Streamable HTTP 版本亦可以使用以上單一請求 SSE。背景工作提交後，工具呼叫隨受理結果結束，之後可用 `job_id` 訂閱工作資源或呼叫 `get_job_status`。

## 訂閱背景工作及工具清單

使用 MCP `2026-07-28` 嘅 `subscriptions/listen`。`server/discover` 會公告 `resources.subscribe` 同 `tools.listChanged`。POST 帶 `MCP-Protocol-Version: 2026-07-28`、`Mcp-Method: subscriptions/listen` 同 `Content-Type: application/json`，`Accept` 同時列出 JSON 同 SSE。請求例子如下。 [Subscriptions](https://modelcontextprotocol.io/specification/2026-07-28/basic/patterns/subscriptions)

```json
{
  "jsonrpc": "2.0",
  "id": "watch-job-1",
  "method": "subscriptions/listen",
  "params": {
    "_meta": {
      "io.modelcontextprotocol/protocolVersion": "2026-07-28",
      "io.modelcontextprotocol/clientInfo": {"name": "ExampleClient", "version": "1.0.0"},
      "io.modelcontextprotocol/clientCapabilities": {}
    },
    "notifications": {
      "toolsListChanged": true,
      "resourceSubscriptions": ["finder-job://status/0f618700-1402-4b45-943d-8a111dc04aa1"]
    }
  }
}
```

- Finder 工作狀態 URI 格式係 `finder-job://status/<job_id>`。工具結果有工作 ID 時可以附上 resource link。要讀取當刻狀態，呼叫 `resources/read`、填寫 `params.uri`，並將同一 URI 傳入 `Mcp-Name`。結果包含狀態、完成項數、複製位元組及撞名標記。逐項結果、撞名解決方法同可用操作由 `get_job_status` 提供。
- 第一個事件 `notifications/subscriptions/acknowledged` 列出獲接受嘅 filter。訂閱只涵蓋目前 Bearer 有權讀取嘅 Finder 工作 URI。每個事件嘅 `params._meta["io.modelcontextprotocol/subscriptionId"]` 都係原始訂閱請求嘅 `id`。
- `notifications/resources/updated` 傳回變更咗嘅 URI。收到後重新讀取 resource。Finder 每兩秒檢查已儲存嘅工作狀態，同一間隔內幾次變更可能合併成一次更新。首次收到 acknowledgment 或重新連線後，應直接讀取當刻狀態。
- `notifications/tools/list_changed` 表示目前 Bearer 可見嘅工具清單改變，例如 ACL 更新令某個工具可用或不可用。重新呼叫 `tools/list` 更新快取。

每條訂閱最多提出 8 個 URI。每個 Finder 帳戶最多同時開 4 條串流，每個程序最多 64 條，上限同時計算進度同訂閱。訂閱名額滿時回傳 `429` 同 `Retry-After`。訂閱最多維持 5 分鐘，閒置期間定時送出 SSE comment。關閉 HTTP response 即可取消訂閱，重連會開新訂閱並重新驗權。

Finder 在訂閱存續期間重新驗證 Bearer，並在工作更新前核對讀取權限。當 Bearer 過期、被撤銷或驗證失敗時，串流停止。ACL 令已訂閱工作變得不可讀時，Finder 結束訂閱。Client 可按新權限重新訂閱；需要較舊嘅 MCP 版本時，可用 `get_job_status` 查詢背景工作。 [MCP resources](https://modelcontextprotocol.io/specification/2026-07-28/server/resources)
