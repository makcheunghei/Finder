# 設定 Finder MCP

Finder 預設關閉 MCP。啟用後，Finder 自行簽發 OAuth access token 同個人 Token，兩種方式都可連接同一個 HTTPS `/mcp`。已登入而且有效嘅普通 Finder 帳戶可自行授權。檔案、來源、資料夾同群組權限即時沿用該帳戶嘅 Finder 設定，授權嘅操作範圍只係上限。

## 啟用 Finder 本地授權

喺 Finder 設定檔加入以下頂層欄位，再重新啟動 Finder。`resourceURL` 用客戶端實際連接嘅 HTTPS 網址，路徑固定為 `/mcp`。

```yaml
mcp:
  enabled: true
  resourceURL: https://finder.example.com/mcp
```

Finder OAuth issuer 係資源網址嘅 origin，例如 `https://finder.example.com`。客戶端從 `/.well-known/oauth-protected-resource/mcp` 取得資源同 issuer，再由根路徑 `/.well-known/oauth-authorization-server` 探索 OAuth 端點。Finder Web 掛載喺子路徑時，MCP 資源同 OAuth 端點仍由 origin 根路徑提供。

本地授權依賴有效嘅 Finder 帳戶。啟用 Finder `NoAuth` 模式時，本地 MCP 憑證暫停使用。

## 選擇授權方式

- **OAuth**　支援 OAuth 嘅 MCP 客戶端可開啟 Finder 網頁登入及授權。授權時可核對客戶端名稱、回呼主機同所需操作，並選擇允許或拒絕。在 Finder Web 或 iPhone、iPad App 的「帳號」→「MCP 連接」可查看及撤銷已授權的客戶端。 [OAuth 客戶端連接指南](OAUTH.md)
- **個人 Token**　喺 Finder Web 或 iPhone、iPad App 的「帳號」→「MCP 連接」→「個人 Token」直接建立，再將 Token 貼入客戶端嘅 Bearer token 欄位。預設唯讀，有效期 14 日。可選「跟隨帳戶檔案權限」加入一般寫入，再按需要逐項選擇其他權限。 [個人 Token 指南](TOKEN.md)

| 操作範圍 | Finder 操作 |
| --- | --- |
| `finder:read` | 瀏覽、讀取、搜尋及查詢可見資源 |
| `finder:create` | 新增檔案或資料夾 |
| `finder:modify` | 改動現有項目 |
| `finder:delete` | 刪除、搬移來源及其他需要刪除權限嘅操作 |
| `finder:download` | 簽發短效下載連結，亦須有讀取同來源下載權限 |
| `finder:share` | 建立、查詢同更新分享，亦須有 Finder 分享權限 |
| `finder:revoke` | 查詢同撤銷分享，亦須有 Finder 分享權限 |
| `finder:purge` | 永久清理，仍須喺 Finder 介面確認 |
| `finder:admin` | 管理操作，亦須有 Finder 管理員權限 |

每次請求都核對當前帳戶、來源權限及路徑規則。跨來源工具會逐端核對。帳戶擁有分享或管理權限時，客戶端仍須取得相應操作範圍。用戶可喺 MCP 管理入口撤銷自己嘅個人 Token 或 OAuth 授權。

## 連接及驗證

```sh
curl --fail-with-body https://finder.example.com/.well-known/oauth-protected-resource/mcp
```

MCP 客戶端可依 `401 WWW-Authenticate` 嘅 `resource_metadata` 欄位探索授權伺服器。初始操作範圍係 `finder:read`。收到 `403 insufficient_scope` 時，核對缺少嘅 scope，再用 Finder 同意所需操作。

同一個 HTTPS `/mcp` 支援四個協定版本，各版本的 POST 都使用 `Authorization: Bearer …`。連線後可呼叫 `tools/list`，再用已授權來源的檔案試行 `read_file`。 [支援的客戶端及版本](CLIENTS.md)

- `2025-11-25`、`2025-06-18` 同 `2025-03-26` 先 POST `initialize` 協商，再 POST `notifications/initialized`。Finder 回傳空的 HTTP `202 Accepted`。後續 POST 使用協商所得的版本，`2025-03-26` 客戶端可省略版本 header。 [握手及工具呼叫](CLIENTS.md#舊版-streamable-http-握手)
- `2026-07-28` 可先用 `server/discover`。每次 POST 帶 `MCP-Protocol-Version: 2026-07-28` 同 `Mcp-Method`。呼叫工具或讀取 resource 時，`Mcp-Name` 同 body 嘅工具名稱或 URI 一致。JSON-RPC `params._meta` 須包含 `io.modelcontextprotocol/protocolVersion` 同 `io.modelcontextprotocol/clientCapabilities`。 [Streamable HTTP](https://modelcontextprotocol.io/specification/2026-07-28/basic/transports/streamable-http)

## 沿用外部 OAuth（兼容模式）

已有外部 OAuth 整合可保留原來配置。Finder 偵測到任何外部 OAuth 欄位時，必須集齊 `issuer`、`introspectionURL`、`introspectionClientID`、`introspectionSecretFile` 同 `grantsFile` 才可啟用。舊設定完整時，`/mcp` 沿用該外部授權伺服器。

1. 設定 Finder 資源識別碼，例如 `https://finder.example.com/mcp`。授權伺服器須支援這個 resource indicator，並將相同完整 URL 放進 access token 的 introspection `aud`。OAuth 客戶端依授權伺服器設定使用預先登記的 client ID 或 Client ID Metadata Document。
2. 建立 Finder 專用的 confidential client，用來呼叫 RFC 7662 introspection endpoint。支援 `client_secret_basic`，以 HTTPS 提供 endpoint。將 secret 放入只供 Finder 服務帳戶讀取的檔案。
3. 令 introspection 回應提供 `active`、`iss`、`aud`、`exp`、`sub`、`client_id` 及空格分隔的 `scope`。Finder 同時驗證存在的 `nbf` 及 `token_type`。如果授權伺服器的預設 introspection 回應省略 `iss`、`aud` 或 `client_id`，先在該伺服器設定回應 claim。授權伺服器須只讓適用於 Finder 嘅 access token 通過上述檢查，並在撤銷 token 後即時回報失效。 [RFC 7662](https://www.rfc-editor.org/rfc/rfc7662.html)

在現有設定檔使用完整嘅外部 OAuth 欄位。

```yaml
mcp:
  enabled: true
  resourceURL: https://finder.example.com/mcp
  issuer: https://login.example.com/realms/finder
  introspectionURL: https://login.example.com/realms/finder/protocol/openid-connect/token/introspect
  introspectionClientID: finder-resource
  introspectionSecretFile: /run/secrets/finder-mcp-introspection
  grantsFile: /etc/finder/mcp-grants.json
```

`mcp-grants.json` 使用以下格式。按授權伺服器 introspection 回傳的 `sub` 和 **使用 MCP 的 OAuth 客戶端** `client_id` 填寫。此 client ID 與 Finder 用於 introspection 的 ID 各有用途。從 Finder 帳戶資料取得數字 ID，使用原樣十進制數值寫入 JSON。路徑以 Finder 帳戶在該來源的根目錄起算，`/` 代表整個帳戶來源範圍。

```json
[
  {
    "subject": "example-account-subject",
    "client_id": "finder-mcp-client",
    "finder_user_id": 42,
    "permissions": {
      "finder:read": {
        "Documents": ["/Projects/Example"]
      },
      "finder:create": {
        "Documents": ["/Projects/Example/Drafts"]
      }
    }
  }
]
```

啟用後，Finder 取 access token scopes、本機映射、Finder 帳戶權限、來源權限同路徑規則嘅交集。跨來源工具逐端檢查。外部模式沿用 `finder:share` 管理及撤銷分享。授權檔喺每次驗權時讀取。修改授權檔時，先寫入同一目錄嘅暫存檔、核對內容並以 rename 一次替換。撤權可移除對應嘅映射、收窄 scope 或路徑、撤銷 OAuth token 或調整 Finder 帳戶權限。

## 啟用檔案條件覆寫及編輯

透過 `write_file` 覆寫或用 `edit_file` 改動原檔時，來源須列入 `mcp.exclusiveWriteSources`。用 `edit_file` 加上 `save_as` 則可把編輯結果儲存為同一來源的新檔。目的地資料夾須已存在，檔名須未被佔用。客戶端需要原檔的 `finder:read`、目的地的 `finder:create` 同兩個路徑當前的 Finder 權限。來源掛載須支援同一檔案系統內的原子、不覆蓋 rename。 [編輯原檔及另存新檔](EDITING.md)

```yaml
mcp:
  # 與上文 HTTPS MCP 設定放在同一個 mcp 區塊。
  exclusiveWriteSources:
    - Documents
```

此設定表示營運者確認來源只由同一個 Finder backend process 寫入。該實例的 Web、App、WebDAV、分享、背景工作同 MCP 互相協調寫入。條件寫入在最後比對檔案版本及替換檔案時取獨佔鎖。一般上傳先在暫存檔接收內容，提交才加入協調。在另一項寫入正提交時，以 `BUSY` 或 `CONFLICT` 回報。

檔案及來源的私用 `trashPath` 暫存區須位於同一個支援原子 rename 的本機檔案系統。暫存區須由服務帳戶擁有，目錄模式為 `0700`。後端使用已開啟檔案的裝置 ID、inode、ctime、mtime 及大小辨認版本，替換時保留原檔模式及支援的延伸屬性。WebDAV、Finder REST 同背景工作使用一般寫入鎖。即時或批量檔案操作繁忙時，條件寫入可能需要稍後再試。多個 backend process、其他可寫的 SMB／NFS 掛載、同步或還原程式、本機 shell 同其他直接檔案系統寫入者均在此保證範圍以外。啟用前移除這些路徑的寫權。維護需要直接改檔時，先停 Finder。請把來源名稱同 Finder 顯示名稱對齊，並保留 `expected_version` 或完整 SHA-256 `expected_hash`。版本衝突後重新讀取，再由用戶決定是否提交新請求。

## 重試、工作續傳與稽核

- 首次提交變更前保存 `request_id` UUID。重試相同操作沿用 UUID。UUID 綁定帳戶、工具及正規化參數。重播原結果前重新驗權。
- 同步操作可在完成後至少 24 小時內取回原結果。背景工作未完成時保留重試資料，完成或取消後再保留至少 24 小時。程序在檔案提交與保存結果之間中斷時，Finder 保留原 UUID 並拒絕重做未確定的同步操作。先從 Finder 核對結果，再決定下一次操作。
- Finder 背景工作保存本地授權紀錄嘅內部參照。OAuth 刷新 access token 時會沿用原授權，工作仍可繼續。撤銷授權、授權到期或失去相關檔案權限時，後端喺下一次驗權時停止受影響操作。新 OAuth 授權同新個人 Token 各自綁定獨立授權紀錄。
- 外部 OAuth 兼容模式沿用原有續傳流程。暫停後如 access token 已過期，以同一 Finder 帳戶、OAuth issuer、subject、client ID 同授權範圍取得新 token，再呼叫 `control_job` 嘅 `resume`。
- 在 Finder SQLite 的 `finder_mcp_audit` 查閱帳戶 ID、客戶端 ID、工具、請求 UUID、工作 ID、時間及結果。敏感操作結果在 `finder_mcp_requests` 加密保存；請維持 Finder 持久的簽署金鑰。輪換該金鑰會令已有加密引用、重試資料及游標失效。OAuth 密碼、access token、完整簽名連結及檔案內容不會進入 MCP 稽核。

## 分享連結與 MCP 授權

- `create_share` 建立 Finder 分享。已發出嘅連結按分享本身嘅到期時間、密碼、下載或上傳限制同 Finder 權限運作。要停止已發出嘅分享連結，請喺 Finder 撤銷該分享，或透過有撤銷分享授權嘅 MCP 客戶端處理。
- `get_download_url` 發出指定檔案版本嘅短效連結，預設 5 分鐘，最長 15 分鐘。每次兌現都重驗簽發時嘅授權、Finder 讀取與下載權限、路徑同版本。本地 OAuth 使用原授權紀錄重驗。外部 OAuth 跟隨簽發連結時所用嘅 access token。重試原請求會沿用原到期時間。

## 支援範圍及停用

- MCP HTTP 以 `Authorization: Bearer …` 接收個人 Token 或 OAuth access token。Finder Web、iPad、iPhone 用 Finder session 登入。MCP 永久清理預覽會提供 Finder 確認頁，須以同一 Finder 帳戶登入並在介面確認後才可提交。 [工作及永久清理操作](JOBS.md)
- 工具呼叫可回傳 JSON，亦可在客戶端接受 SSE 並提供 `progressToken` 時串流該次操作的進度。`2026-07-28` 客戶端可 POST `subscriptions/listen` 訂閱獲授權的 Finder 工作資源同工具清單變更。各版本均可用 `job_id` 及 `get_job_status` 輪詢。連線中斷後，已受理工作可按原 UUID 或 `list_jobs` 尋回。 [進度及訂閱事件](EVENTS.md)
- 檔案版本及安全寫入依賴 Linux 或 macOS 的檔案系統功能。文字工具每次寫入輸入上限為 4 MiB，全文掃描最多 64 MiB，`resources/read` 二進制內容最多 8 MiB。適用的較大二進制可用短效下載連結。改動原檔、覆寫同 `save_as` 的權限及來源要求見編輯指南。 [文字檔案編輯](EDITING.md)
- 將 `mcp.enabled` 設為 `false` 並重新啟動 Finder，會停用 `/mcp`、本地 OAuth、MCP 授權管理、受保護資源中繼資料、短效下載及永久清理確認入口。以 MCP 授權提交的背景工作在下一次驗權時會停止，普通 Finder 功能仍可使用。要停用既有 Finder 分享，可從正常分享管理介面撤銷。
