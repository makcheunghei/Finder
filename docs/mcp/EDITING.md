# 用 Finder MCP 編輯文字檔案

先用 `read_file` 取得文字和 `version`，再把 `version` 填入 `edit_file` 的 `expected_version`。如要以完整 SHA-256 核對，可在讀取時加上 `include_hash: true`，將結果的 `hash` 填入 `expected_hash`。至少提供一項，兩項都提供時兩者均須吻合。

`old_str` 須在原文恰好出現一次。以下是 `edit_file` 的 `arguments` 範例。請將版本值換成剛才讀到的值，並為這次操作產生新的小寫 UUID。

```json
{
  "request_id": "00000000-0000-4000-8000-000000000003",
  "source": "Demo",
  "path": "/notes.txt",
  "expected_version": "<version>",
  "old_str": "第一稿",
  "new_str": "第二稿",
  "save_as": "/Drafts/notes.txt"
}
```

| 操作 | 要求 |
| --- | --- |
| `edit_file` 加 `save_as` | `finder:read` 及 `finder:create`。原檔保留，副本放在同一來源已存在的資料夾，檔名須未被佔用。 |
| `edit_file` 省略 `save_as` | `finder:read` 及 `finder:modify`，來源須允許原地修改。 |
| `write_file` 建立新檔 | `finder:create`。提供 `source`、`path`、`content` 及 `request_id`。 |
| `write_file` 加 `overwrite: true` | `finder:modify`、版本或雜湊條件，以及允許原地修改的來源。 |

每次操作還須符合相關路徑的 Finder 權限。文字寫入輸入上限為 4 MiB，編輯時合計 `old_str` 和 `new_str`。文字掃描上限為 64 MiB，二進位 `resources/read` 上限為 8 MiB。

## 允許原地修改

預設的 `mcp.exclusiveWriteSources` 是空陣列。只有確定整個來源均由同一個 Finder 後端程序負責寫入，才可在 [MCP 設定](SETUP.md)的 `mcp` 物件內加入該來源名稱，例如 `"exclusiveWriteSources": ["Demo"]`。儲存設定後重建容器。

這個清單代表部署者對寫入方式的確認。若其他 Finder 實例、SMB／NFS 使用者、本機程式或同步服務也可改寫該來源，請保持清單為空，改用 `save_as`。另存時仍須有支援同一檔案系統內原子改名且不覆蓋既有檔案的儲存空間。

遇到 `CONFLICT` 時請重新讀取檔案，核對內容及目的地，再決定是否用新 UUID 提交。只有在連線中斷、重試同一請求時才沿用原來的 `request_id` 及參數。
