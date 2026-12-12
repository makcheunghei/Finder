# 用 Finder OAuth 連接 MCP

在支援 OAuth 的客戶端加入 Streamable HTTP 伺服器，填入 Finder 的完整資源網址，例如 `https://finder.example.com/mcp`。伺服器須已[啟用 MCP](SETUP.md)。只支援手動 Bearer 憑證的客戶端可使用[個人 Token](TOKEN.md)。

1. 客戶端開啟瀏覽器後，以要授權的 Finder 帳戶登入。
2. 核對帳戶、客戶端名稱及 ID、回跳主機、完整回跳網址和要求的操作。選擇「同意授權」或「拒絕」。
3. 返回客戶端，用 `tools/list` 及 `list_sources` 檢查可見範圍。要終止連接，可在 Finder「帳號」→「MCP 連接」下的 OAuth 清單撤銷該筆授權。

## 客戶端登記

先向 `/.well-known/oauth-protected-resource/mcp` 查詢資源及簽發者，再從簽發者的 `/.well-known/oauth-authorization-server` 取得以下端點。即使網頁使用子路徑，這兩個探索端點仍在網站根目錄。

以 JSON POST 到 `registration_endpoint` 登記公開客戶端，並保存回傳的 `client_id`。需要換發憑證時，在登記時一併列出 `refresh_token`。

```json
{
  "client_name": "文件搜尋",
  "redirect_uris": ["http://127.0.0.1:49152/callback"],
  "token_endpoint_auth_method": "none",
  "grant_types": ["authorization_code", "refresh_token"],
  "response_types": ["code"]
}
```

最多可登記五個完整 HTTPS 回跳網址，或使用帶明確連接埠的 `http://127.0.0.1` 或 `http://[::1]` 本機網址。授權及兌換時的 `redirect_uri` 必須與登記值完全一致。未獲同意的登記有效 24 小時。獲同意後可從最後一次同意起重用 30 日，仍有有效授權時亦可使用相應登記。

## 授權和兌換

每次連接產生獨立的 PKCE verifier 和 `state`。用瀏覽器開啟 `authorization_endpoint`，附上下列查詢參數。

| 欄位 | 值 |
| --- | --- |
| `response_type` | `code` |
| `client_id` | 登記取得的 ID |
| `redirect_uri` | 完整已登記回跳網址 |
| `resource` | 完整 HTTPS MCP 資源網址，包含 `/mcp` |
| `code_challenge_method` | `S256` |
| `code_challenge` | PKCE verifier 的 SHA-256，以無填充 Base64url 編碼 |
| `state` | 客戶端為這次請求產生的值 |
| `scope` | 以空格分隔的[操作範圍](SETUP.md#選擇授權方式)，省略時為 `finder:read` |

收到回跳請求後核對 `state` 和 `iss`，再處理 `code` 或 `error`。拒絕授權時會收到 `error=access_denied`。授權碼有效兩分鐘，只可成功兌換一次。

向 `token_endpoint` 以 `application/x-www-form-urlencoded` POST 傳送 `grant_type=authorization_code`、`code`、`client_id`、`redirect_uri`、`code_verifier` 及相同的 `resource`。每次 [MCP 請求](CLIENTS.md)使用 `Authorization: Bearer <access_token>`。

## 換發及撤銷

- Access token 最長有效 15 分鐘。只登記 `authorization_code` 的客戶端到期後須重新授權。已登記換發功能的授權自首次簽發起有效 14 日，換發不會延長期限。
- 換發時向 `token_endpoint` 送出 `grant_type=refresh_token`、`client_id`、`refresh_token` 及原有 `resource`。同一筆授權每次只進行一次換發，收到回應後一併更新兩個 token。可用 `scope` 收窄授權，之後的換發會沿用收窄後的範圍。
- 重用已換走的 refresh token 會令該筆授權被撤銷。遇到 `invalid_grant` 時，重新開啟授權流程。新授權有獨立 ID，不能代替原有[工作授權](JOBS.md)。
- 客戶端亦可向 `revocation_endpoint` 以表單 POST 傳送自己的 `client_id` 和 `token`，撤銷相應授權。
