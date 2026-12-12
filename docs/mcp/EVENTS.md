# Finder MCP 串流事件

向同一個 HTTPS `/mcp` 發送 POST。按[客戶端指南](CLIENTS.md)提供 Bearer 憑證及版本所需標頭，並使用 `Accept: application/json, text/event-stream`。客戶端須能處理 JSON 和伺服器傳送事件（SSE）兩種回應。

## 跟進單次工具呼叫

兩個支援版本都可在 `tools/call` 的 `params._meta.progressToken` 提供字串或整數。每個同時進行的請求請用獨立 token。Finder 可先以 `notifications/progress` 回傳 token 及起始進度，再發送沿用原請求 `id` 的 JSON-RPC 結果。若未提供 token 或串流名額已滿，工具可直接回傳 JSON。

[背景工作](JOBS.md)受理後，這次工具呼叫便會結束。要查看工作是否完成，兩個版本都可用 `job_id` 呼叫 `get_job_status`。使用 `2026-07-28` 的客戶端亦可訂閱工作資源。

## 訂閱工作和工具清單

`2026-07-28` 的 `server/discover` 會公告 `resources.subscribe` 和 `tools.listChanged`。使用 `Mcp-Method: subscriptions/listen`，將以下 URI 的 UUID 換成實際 `job_id`。

```json
{
  "jsonrpc": "2.0",
  "id": "watch-job-1",
  "method": "subscriptions/listen",
  "params": {
    "_meta": {
      "io.modelcontextprotocol/protocolVersion": "2026-07-28",
      "io.modelcontextprotocol/clientCapabilities": {}
    },
    "notifications": {
      "toolsListChanged": true,
      "resourceSubscriptions": ["finder-job://status/00000000-0000-4000-8000-000000000004"]
    }
  }
}
```

| 事件 | 客戶端處理 |
| --- | --- |
| `notifications/subscriptions/acknowledged` | 核對已接受的訂閱，再讀取當前狀態。事件的 `params._meta["io.modelcontextprotocol/subscriptionId"]` 對應原請求的 `id`。 |
| `notifications/resources/updated` | 用 `resources/read` 重新讀取該 URI，`params.uri` 和 `Mcp-Name` 都填相同值。需要逐項結果或撞名選項時用 `get_job_status`。 |
| `notifications/tools/list_changed` | 再呼叫 `tools/list` 更新可見工具。 |

Finder 每兩秒檢查狀態，期間多次變更可能合併。每條訂閱最多 8 個 URI，每個帳戶最多 4 條串流，每個程序最多 64 條，進度和訂閱共用名額。訂閱名額已滿時按 HTTP `429` 的 `Retry-After` 稍後重試。

訂閱最多維持五分鐘。關閉 HTTP 回應即可取消訂閱。憑證到期、被撤銷或失去工作讀取權限時，串流可能提早結束。重連時重新訂閱並讀取當前狀態。
