# Finder MCP 背景工作

`copy_item`、`move_item`、`delete_item`（實際提交）、`restore_item`、`compress_items` 及 `extract_archive` 都會建立工作。回應的 `state: queued` 表示伺服器已受理，請用 `job_id` 呼叫 `get_job_status`，核對完成狀態和逐項結果。亦可用 `list_jobs` 尋回工作。

## 建立和解開壓縮檔

兩項工具都需要 `finder:read` 和 `finder:create`。帳戶須能讀取和下載原檔，並能在目的地新增項目。每次請求指定一個 `source`，所有路徑都從該帳戶在來源內的根目錄起算。以下 JSON 是 [`tools/call`](CLIENTS.md) 的 `params.arguments` 範例。請替換來源、路徑和 UUID。

**`compress_items`** 可使用 `zip` 或 `tar.gz`。`paths` 是要封存的項目，`dest_path` 包括新檔的名稱和副檔名。

```json
{
  "request_id": "00000000-0000-4000-8000-000000000001",
  "source": "Demo",
  "paths": ["/Photos", "/notes.txt"],
  "dest_path": "/Trip.zip",
  "format": "zip",
  "on_conflict": "rename"
}
```

**`extract_archive`** 將整個壓縮檔解開至指定資料夾。先確認上一步完成，再按工作結果的實際檔名填寫 `archive_path`。以下假設產生的是 `/Trip.zip`。

```json
{
  "request_id": "00000000-0000-4000-8000-000000000002",
  "source": "Demo",
  "archive_path": "/Trip.zip",
  "dest_path": "/Unpacked",
  "on_conflict": "skip"
}
```

兩項工具的 `on_conflict` 可用 `rename` 保留兩者，或用 `skip` 略過撞名項目。處理後要核對各項目的 `state` 和 `to_path`。

## 控制工作

提交變更前，為每次操作產生獨立的小寫 UUID 作為 `request_id`。連線中斷時，以同一授權、相同參數及原 UUID 重試。改動參數或另發操作時使用新 UUID。由 0.9.0 遷移的舊請求識別碼只用於防止重做，請先核對原有結果。

`get_job_status` 會列出目前的 `actions`。只提交當下可用的操作。呼叫 `control_job` 時提供 `job_id`、`action` 及該次控制操作的 `request_id`。

- 暫停用 `pause`，可繼續時用 `resume`。`restart` 會重做未完成部分。`cancel` 會停止未完成工作，請核對已提交的項目。
- 撞名時讓使用者從 `conflict.choices` 選擇，再用 `resolve` 提交 `choice` 和目前的 `conflict.token`（填入 `token`）。取得使用者同意後才開啟 `apply_all`。若回報 `CONFLICT`，重新讀取狀態。
- 有 `undo` 時，可用具備相應權限的同一帳戶提交復原操作，以回應的 `restore_job_id` 跟進新工作。

MCP 工作會核對原有授權。OAuth 正常換發可保留同一筆授權，重新授權或新建個人 Token 會取得另一筆授權。請勿假設更換憑證後仍能繼續原本的工作。[串流進度及工作訂閱](EVENTS.md)

## 在 Finder 確認永久清理

1. 以 `list_trash` 取得要清理的 `trash_id`。清理需要 `finder:read` 和 `finder:purge`。
2. 呼叫 `delete_item`，設定 `permanent: true` 及 `dry_run: true`，`items` 內每項填寫 `trash_id`。取得清單和 `confirmation_url`。
3. 使用者用同一 Finder 帳戶在瀏覽器打開確認頁，核對清單後按「確認永久清理」，再將頁面上的確認識別碼交給客戶端。
4. 用原授權、相同 `items` 和 `permanent: true` 再呼叫 `delete_item`，省略 `dry_run`，加入 `confirmation_id` 和新 `request_id`。用回傳的 `job_id` 查詢結果。

確認自預覽起五分鐘有效，只可用來受理一次工作。若目標已改變或確認已過期，須重新預覽和確認。
