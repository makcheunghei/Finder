# 設定 Finder MCP

0.10.0 的 Go 後端預設關閉 MCP。啟用後，支援 Streamable HTTP 的客戶端可使用 Finder 簽發的 OAuth access token 或個人 Token，連接同一個 HTTPS `/mcp`。每次操作都要同時符合憑證的授權範圍及 Finder 帳戶當前的來源和路徑權限。

## 啟用 Finder 本地授權

先完成 [Docker 部署](../../DEPLOY.md)及 HTTPS 反向代理設定。將下列欄位合併到 `finder.json` 的頂層，保留原有的 `listen`、`database`、`sources` 等欄位。用實際網址取代範例，已有 `mcp` 物件時直接修改該物件。

```json
{
  "baseURL": "/",
  "publicURL": "https://finder.example.com/",
  "mcp": {
    "enabled": true,
    "exclusiveWriteSources": []
  }
}
```

Finder 會從 `publicURL` 的 HTTPS 協定、主機及連接埠推算資源網址。範例的資源是 `https://finder.example.com/mcp`。可省略 `mcp.resourceURL`，如有填寫，必須與推算值完全一致。

即使網頁使用 `baseURL` 為 `/finder/` 及 `publicURL` 為 `https://finder.example.com/finder/`，以下路徑仍位於網站根目錄。代理須保留這些路徑、授權標頭及 MCP 請求標頭，使用串流時也須及時轉送事件。

| 路徑 | 用途 |
| --- | --- |
| `/mcp` 及 `/mcp/` 下的路徑 | MCP 請求、Finder OAuth 端點及短效下載 |
| `/.well-known/oauth-protected-resource/mcp` | 客戶端探索資源網址及簽發者 |
| `/.well-known/oauth-authorization-server` | 客戶端探索登記、授權、換發及撤銷端點 |

在 `deploy/self-hosted` 重新建立容器，然後核對回應的 `resource` 及 `authorization_servers`。這一步只驗證探索端點，讀取檔案仍需授權。

```sh
docker compose up -d --force-recreate --wait finder &&
curl --fail-with-body https://finder.example.com/.well-known/oauth-protected-resource/mcp
```

## 選擇授權方式

- **[Finder OAuth](OAUTH.md)**　客戶端開啟瀏覽器，用自己的 Finder 帳戶登入，核對回跳網址及所要求的操作，再決定是否同意。
- **[個人 Token](TOKEN.md)**　在「帳號」→「MCP 連接」建立，貼到客戶端的 Bearer token 欄位。預設唯讀，有效期 14 日。

| 操作範圍 | 可授權的操作 |
| --- | --- |
| `finder:read` | 瀏覽、搜尋、讀檔、查詢工作及資源 |
| `finder:create` | 新增檔案或資料夾，配合讀取權限提交複製、壓縮、解壓縮及還原工作 |
| `finder:modify` | 修改現有項目 |
| `finder:delete` | 移入回收筒、搬移時刪除來源項目 |
| `finder:download` | 配合讀取權限取得短效下載連結 |
| `finder:share` | 建立、查詢及管理分享 |
| `finder:revoke` | 查詢及撤銷分享 |
| `finder:purge` | 配合讀取權限及 Finder 網頁確認，永久清理回收筒項目 |
| `finder:admin` | 管理操作，帳戶也須具備管理員權限 |

## 連接及驗證

在[相容客戶端](CLIENTS.md)加入上述資源網址，先請求 `finder:read`。依次呼叫 `tools/list`、`list_sources`，再用 `read_file` 讀取一個已知可見的測試文字檔。收到 `401` 時核對憑證及資源網址。收到 `403 insufficient_scope` 時，按 `WWW-Authenticate` 列出的 `scope` 檢查授權。

- [文字編輯](EDITING.md)說明如何另存新檔，以及何時可將來源列入 `exclusiveWriteSources`。
- [背景工作](JOBS.md)說明如何建立壓縮檔、查詢工作及確認永久清理。[串流事件](EVENTS.md)列出進度和訂閱方式。
- `get_download_url` 產生的連結預設有效 5 分鐘，最長 15 分鐘。下載時會再驗證授權、檔案權限及版本。`create_share` 建立的分享有獨立的有效期及限制，要停止分享請另行撤銷該分享。

## 從舊版升級或停用

[離線遷移](../MIGRATION.md)可轉換符合條件的 Finder 本地 OAuth 及個人 Token 記錄。保留原 HTTPS 資源網址，核對客戶端能使用 `2025-11-25` 或 `2026-07-28`。新版設定不接受舊版外部 OAuth introspection 及授權映射欄位。原先使用外部授權的客戶端須改用 Finder 本地授權。

要停用單一連接，請在「MCP 連接」撤銷對應的授權或 Token。要關閉整個服務的 MCP，將 `mcp.enabled` 設為 `false`，再按上面指令重建容器。
