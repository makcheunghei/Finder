# 從 0.9.0 遷移至 0.10.0 Build 23

新 Go 後端使用新的 SQLite 結構及 `finder.json`。P5 工具讀取舊主庫、索引庫和檔案快照，在另一個目錄建立 `finder.sqlite`。**工具不會搬移檔案、回收筒內容或切換服務。** 全新安裝請直接看[部署指南](../DEPLOY.md)。

## 1. 保存一致的舊資料

1. 保留原映像、Compose 定義、`finder.yaml`、環境設定及所有資料卷。先讓檔案工作結束，等待分享上傳收據到期，停止舊服務及其他寫入程序。遷移期間勿執行 `docker compose down -v`。
2. 記錄停止寫入時的 Unix 時間（秒），同時保存主庫、索引庫和每個來源父目錄的快照。來源快照須包含 `files` 和 `trash`，亦要保留已有的 `stage` 及 `park`。普通逐檔複製可能改變 inode，影響回收筒及資料庫對賬。
3. 用 SQLite 備份功能取得兩份獨立資料庫備份，確保已提交的 WAL 資料一併寫入。只在備份上設 `PRAGMA journal_mode=DELETE`，關閉連接，再確認沒有 `-wal`、`-shm` 或 `-journal` 伴隨檔。切勿刪除原庫的 WAL 來滿足檢查。
4. 將舊設定中實際使用的來源及驗證政策轉為私有 JSON，保留 `server.sources` 各項的 `name`、`path`、`config` 和原有 `auth`。舊容器路徑、唯讀限制、回收筒路徑及權限規則都要按原值保留。另用新版 [finder.json.example](../deploy/self-hosted/finder.json.example) 準備新服務設定。

將輸入以唯讀方式掛載。資料庫備份及私有 JSON 須由執行者擁有，檔案模式為 `0600` 或 `0400`，備份目錄為 `0700` 或 `0500`。使用實體路徑，避免符號連結。輸出須位於獨立、可寫且屬於執行者的 `0700` 目錄內。

## 2. 盤點及對賬

取得同版[完整原始碼](SOURCE.md)。保留 [P5 工具](../tools/rewrite/p5/)、[舊庫結構清單](backend-rewrite/phase-0/schema-catalog.json)、[檢查用 SQL](backend-rewrite/phase-0/sql/schema.sql) 和 [新版資料庫結構](../backend/internal/store/migrations/) 的相對位置。

以下在專案根目錄使用 Python 3 和 Bash 執行。範例沿用舊版單一來源 `Files`，舊容器路徑為 `/storage/files`。請先按實際情況填寫路徑。`snapshot-time` 是只含上述 Unix 秒數的文字檔。

```bash
snapshot=/srv/finder-backup/snapshot
work="$HOME/finder-migration"
volume="$snapshot/volume1"
cut=$(cat "$snapshot/snapshot-time")
umask 077
mkdir -m 0700 "$work"
pair=(--main "$snapshot/main.sqlite" --index "$snapshot/index.sqlite")
python3 tools/rewrite/p5/migrate.py --inventory-only "${pair[@]}" &&
python3 tools/rewrite/p5/reconcile_sources.py "${pair[@]}" \
  --source "Files=$volume" --alias "Files=/storage/files" \
  --report "$work/reconciliation.json"
```

`--source` 指向包含 `files` 及 `trash` 的父目錄。多個來源須逐一提供。請檢視對賬報告中的差異，即使命令成功也可能有未匹配的項目。來源、回收筒或工作記錄有未解決差異時，保留快照並先查明原因。

## 3. 轉換及驗證

`--source-path` 指向快照中實際的 `files` 目錄。用 `--source-map` 將舊來源名稱和舊容器路徑對應到新名稱。每個啟用中的來源均須有對應項目。每次 `--output` 指定的子目錄都必須尚未存在。

若有仍有效的 Finder 個人 Token、OAuth 授權或授權碼，請在下方 `options` 內加入 `--mcp-resource-url https://finder.example.com/mcp`，網址須與原授權的完整資源網址一致。未使用 MCP 時可沿用範例。

```bash
options=(
  "${pair[@]}"
  --backend-source "$PWD/backend"
  --legacy-config "$snapshot/legacy.json"
  --snapshot-time "$cut"
  --source-map "Files=Files"
  --source-map "/storage/files=Files"
  --source-path "Files=$volume/files"
)
python3 tools/rewrite/p5/migrate.py "${options[@]}" --output "$work/run1" &&
python3 tools/rewrite/p5/verify.py --backend-source "$PWD/backend" \
  --target "$work/run1/finder.sqlite" &&
python3 tools/rewrite/p5/migrate.py "${options[@]}" --output "$work/run2" &&
python3 tools/rewrite/p5/verify.py --backend-source "$PWD/backend" \
  --target "$work/run2/finder.sqlite"
```

核對兩次輸出的 `logical_sha256` 是否一致。亦可在第二次 `verify.py` 加上 `--expect-digest` 及第一次的摘要。查看轉換報告中已遷移、停用和須重建的記錄。新版會重建搜尋索引。若工具拒絕舊結構、權限政策、未結束的工作或無法驗證的加密 TOTP，請保留原服務及快照，勿刪除記錄或放寬權限來繞過檢查。

## 4. 切換及回退

- 選一份通過驗證的輸出作為新 `FINDER_STATE_DIR`，確保 UID 1000 可以讀寫該目錄和 `finder.sqlite`。保留另一份離線副本。已有帳戶時毋須初始管理員密碼。若已成功匯入舊加密 TOTP，執行時須透過 `FINDER_LEGACY_TOTP_KEY` 提供相應舊金鑰。這個執行時設定本身不能代替匯入時的驗證。
- 按[部署指南](../DEPLOY.md)設定掛載。舊版只有 `Files` 時，可將來源父目錄掛到 `/storage/fastdata`，將 JSON 的來源名稱設為 `Files`，檔案和回收筒分別指向 `/storage/fastdata/files` 和 `/storage/fastdata/trash`。移除未使用的第二個來源及對應 Compose 掛載，或另行配置該來源並核對權限。
- 沿用原有 HTTPS 網址及網頁路徑。正式開放寫入前，先在隔離的測試環境驗證登入、來源可見性、唯讀限制、檔案、回收筒、分享及 Apple App。需要 [MCP](mcp/SETUP.md) 時明確啟用，再用原有客戶端核對 `list_sources` 及 `read_file`。待確認的 OAuth 同意頁及永久清理確認須重新申請。舊外部 OAuth 設定不能直接匯入。
- **尚未接受新寫入**時，如需回退，先停新版，核對原資料庫及來源仍與快照一致，再用原映像及部署設定恢復。**已有新寫入**時，先停止所有寫入並另存當前狀態及來源快照，對賬及保留新增內容後才處理回退。直接回蓋舊快照會丟失切換後的變更。
