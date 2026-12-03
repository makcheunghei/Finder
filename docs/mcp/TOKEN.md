# 用 Finder 個人 Token 連接 MCP

啟用 Finder 本機 MCP 授權後，一般 Finder 帳戶登入即可在 Finder Web 或 iPhone、iPad App 內直接建立及撤銷個人 Token。管理員和舊版 API Token 權限均毋須開啟。 [設定 Finder MCP](SETUP.md)

## 建立個人 Token

1. 在 Finder Web 或 iPhone、iPad App 開啟「帳號」→「MCP 連接」→「個人 Token」。確認面板顯示你要授權的帳戶。iPhone、iPad 點「建立個人 Token」開啟表單。
2. 輸入易認的名稱，例如「文件搜尋」。預設為唯讀，有效期 14 日。可選 7、14、30 或 90 日。
3. 如需新增、修改、搬移或移入回收筒，選「跟隨帳戶檔案權限」。按需要個別勾選簽發下載連結、建立及管理分享、撤銷檔案分享、永久清理或管理操作。
4. 按「建立 Token」並確認帳戶及名稱。在 iPhone、iPad 按「複製 Token」再按「完成」。將複製的 Token 貼入客戶端的秘密憑證欄。明文只在這次簽發回應顯示。遺失時可撤銷該 Token，再建立一個新的。

| 選項 | 操作上限 |
| --- | --- |
| 唯讀 | `finder:read` |
| 跟隨帳戶檔案權限 | `finder:read`、`finder:create`、`finder:modify`、`finder:delete` |
| 簽發下載連結 | `finder:download` |
| 建立及管理分享 | `finder:share` |
| 撤銷檔案分享 | `finder:revoke` |
| 永久清理 | `finder:purge`，提交前仍需在 Finder 網頁確認 |
| 管理操作 | `finder:admin`，仍需帳戶具備管理員權限 |

Finder 每次按帳戶當前的來源、資料夾及群組權限驗證。Token 的操作範圍是額外上限。帳戶的來源或資料夾權限收窄後，即使 Token 仍有效，相關工具亦會按新權限執行。

`edit_file` 用 `save_as` 儲存新檔時，需要讀取原檔同新增目的地檔案的權限。直接修改原檔須有修改權限，來源亦須允許條件編輯。 [編輯權限及用法](EDITING.md)

## 在客戶端連接及撤銷

1. 在支援自訂 Bearer 憑證的客戶端加入 MCP 伺服器，傳輸方式選 Streamable HTTP。使用 Finder 設定的 HTTPS MCP 網址，例如 `https://finder.example.com/mcp`。可在 Finder Web 的「MCP 連接」查看該網址。 [客戶端相容版本及握手](CLIENTS.md)
2. 在客戶端的 Bearer token 欄貼上 Token。如果客戶端要求自行填寫 HTTP header，填 `Authorization: Bearer <個人 Token>`。用客戶端的工具清單或 `list_sources` 核對可見的 Finder 來源。
3. 到期或需要更換時，在 Finder Web 或 App 返回「個人 Token」清單，點舊 Token 的「撤銷」並確認。撤銷會終止該 Token 的後續 MCP 請求及工作授權。相同帳戶新建的 Token 有獨立授權，不能續用舊 Token 的工作授權。支援訂閱的客戶端會在 Finder 下次驗證憑證時斷開其串流。 [串流及撤銷行為](EVENTS.md)

如客戶端支援瀏覽器授權，可在客戶端使用 Finder OAuth。在 Finder Web 的「OAuth」或 Finder App 的「OAuth 授權」分頁可查看及撤銷已授權的客戶端。兩者均在「帳號」→「MCP 連接」。 [Finder OAuth 連接指南](OAUTH.md)
