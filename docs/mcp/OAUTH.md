# 用 Finder OAuth 連接 MCP

支援 OAuth 嘅 MCP 客戶端可以用 Finder 網頁登入及授權。喺客戶端新增 Streamable HTTP 伺服器，網址填 Finder 提供嘅 HTTPS 資源 URL，例如 `https://finder.example.com/mcp`，然後選擇 OAuth 連接。 [啟用 Finder MCP](SETUP.md)

1. 客戶端開啟 Finder 後，用你要授權嘅 Finder 帳戶登入。
2. 核對客戶端申報嘅名稱、客戶端 ID、回跳主機同完整回跳網址，再查看所要求嘅操作。按「同意授權」完成連接，或者按「拒絕」取消。
3. 返回客戶端，以工具清單或 `list_sources` 核對可見範圍。Finder 每次按帳戶當前嘅來源、資料夾同群組權限驗證。OAuth scope 只係操作上限。

喺 Finder 網頁「帳號」→「MCP 連接」→「OAuth」可以查看或撤銷自己嘅授權。一般 Finder 帳戶登入後即可授權。用 Bearer token 設定嘅客戶端亦可以使用 Finder 個人 Token。 [個人 Token 指南](TOKEN.md)

## 客戶端如何接入

1. 由 `/.well-known/oauth-protected-resource/mcp` 探索 Finder OAuth issuer，再讀取 issuer 嘅 `/.well-known/oauth-authorization-server`。以下端點用 Finder origin 根路徑，亦適用於將 Finder 網頁掛載喺子路徑嘅部署。 [MCP 授權規格](https://modelcontextprotocol.io/specification/2026-07-28/basic/authorization)
2. 用 OAuth Dynamic Client Registration 登記 public client。向 `registration_endpoint` 以 JSON POST 送出下列資料。Finder 回傳 `client_id` 及已接受嘅資料。登記過嘅 client ID 可喺同一 Finder 使用，包括之後重新授權。

   ```json
   {
     "client_name": "文件搜尋",
     "redirect_uris": ["http://127.0.0.1:49152/callback"],
     "token_endpoint_auth_method": "none",
     "grant_types": ["authorization_code", "refresh_token"],
     "response_types": ["code"]
   }
   ```

   可登記最多五個完整 HTTPS callback，或者帶固定實際 port 嘅 `http://127.0.0.1`／`http://[::1]` callback。每次授權同交換授權碼，都要原樣使用同一個已登記嘅 URI。Finder 喺本機處理登記資料，支援獲派發嘅 client ID。Client ID Metadata Document URL 毋須提供。未經同意嘅登記有效 24 小時。獲同意後，自最後一次同意起可重用 30 日，仍有效嘅授權會保留相應登記。

3. 為每次連接產生獨立 PKCE verifier 同 `state`，用系統瀏覽器開啟 `authorization_endpoint`，將以下欄位放入 query。 `scope` 以空格分隔，未指定時為 `finder:read`。 [操作範圍](SETUP.md#選擇授權方式)

   | 欄位 | 值 |
   | --- | --- |
   | `response_type` | `code` |
   | `client_id` | 登記取得嘅 ID |
   | `redirect_uri` | 完整已登記 callback |
   | `resource` | 完整 Finder MCP URL，例如 `https://finder.example.com/mcp` |
   | `code_challenge_method` | `S256` |
   | `code_challenge` | PKCE verifier 嘅 SHA-256，以無填充 Base64url 編碼 |
   | `state` | 客戶端為當次請求產生嘅值 |

4. 收到 callback 後先核對 `state` 同 `iss`，再處理 `code` 或 `error`。拒絕授權會回傳 `error=access_denied`。同意後，向 `token_endpoint` 以 `application/x-www-form-urlencoded` POST 傳送 `grant_type=authorization_code`、`code`、`client_id`、`redirect_uri`、`code_verifier`，以及相同嘅 `resource`。授權碼有效兩分鐘，只可成功兌換一次。
5. 將 access token 放入每次 MCP HTTP 請求嘅 `Authorization: Bearer <access_token>`，按 MCP 版本傳送所需 headers 及請求資料。 [HTTP 連線及驗證](SETUP.md#連接及驗證)

## 到期、換發同撤銷

| 登記嘅 grant types | Access token | 授權有效期 |
| --- | --- | --- |
| `authorization_code` | 15 分鐘 | 15 分鐘，到期後重新授權 |
| `authorization_code` 加 `refresh_token` | 最長 15 分鐘 | 自首次簽發起 14 日，換發 access token 時保留原到期日 |

- 換發時向 `token_endpoint` 送出 `grant_type=refresh_token`、`client_id`、`refresh_token` 同原有 `resource`。收到回應後一併更新保存嘅 access token 同 refresh token。每個客戶端應將同一筆授權嘅換發串行處理。換發會保留已受理工作嘅授權身分。若指定較少 scopes，縮窄後嘅範圍會套用於該授權及之後換發。
- Finder 偵測到同一 client 喺同一資源重新使用已換走嘅 refresh token 時，會撤銷該筆授權，包括最新 access token 同 refresh token。客戶端收到 `invalid_grant` 後，可開啟 Finder 重新授權。新授權有獨立 ID。
- 用戶可喺 Finder 撤銷授權。客戶端亦可向 `revocation_endpoint` 以表單 POST 傳送自己嘅 `client_id` 同 `token`。撤銷會停止原授權嘅後續請求同工作驗權。新 OAuth 授權、其他客戶端同個人 Token 均無法恢復該筆工作授權。
