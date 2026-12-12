# 用 Finder 個人 Token 連接 MCP

管理員[啟用 MCP](SETUP.md)後，普通 Finder 帳戶可在 Web、iPhone 或 iPad 建立自己的個人 Token。每個客戶端可使用獨立的 Token，方便單獨撤銷。支援瀏覽器授權的客戶端也可使用 [Finder OAuth](OAUTH.md)。

## 建立個人 Token

1. 開啟「帳號」→「MCP 連接」→「個人 Token」，確認顯示的帳戶。iPhone、iPad 請點「建立個人 Token」開啟表單。
2. 輸入易認的名稱，例如「文件搜尋」。預設唯讀，有效期 14 日。可選 7、14、30 或 90 日。
3. 單純搜尋或讀檔可保留唯讀。需要提交壓縮、解壓縮或其他寫入工作時，選「跟隨帳戶檔案權限」。此選項同時允許下表的其他檔案操作，仍受帳戶權限限制。
4. 建立 Token 並確認帳戶及名稱。立即複製 Token，明文只在這次簽發時顯示。遺失時請撤銷再建立。

| 選項 | 操作上限 |
| --- | --- |
| 唯讀 | `finder:read` |
| 跟隨帳戶檔案權限 | `finder:read`、`finder:create`、`finder:modify`、`finder:delete` |
| 簽發下載連結 | `finder:download` |
| 建立及管理分享 | `finder:share` |
| 撤銷檔案分享 | `finder:revoke` |
| 永久清理 | `finder:purge`，提交前仍須在 Finder 網頁確認 |
| 管理操作 | `finder:admin`，帳戶須具備管理員權限 |

來源和路徑權限收窄後，仍有效的 Token 亦會按新權限執行。修改原有文字檔另有[來源及版本要求](EDITING.md)。

## 連接及撤銷

在[相容客戶端](CLIENTS.md)加入 Streamable HTTP 伺服器，使用「MCP 連接」顯示的完整 HTTPS 網址，例如 `https://finder.example.com/mcp`。將 Token 貼入客戶端的 Bearer token 欄位。手動設定 HTTP 標頭時用 `Authorization: Bearer <個人 Token>`。透過 `list_sources` 核對可見來源。

要更換或停止連接，在「個人 Token」清單找到對應名稱，按「撤銷」並確認。撤銷後原 Token 無法再發出已授權請求，串流在下次驗證時會結束。相同帳戶新建的 Token 也有獨立授權，不能接續舊 Token 的[工作授權](JOBS.md)。
