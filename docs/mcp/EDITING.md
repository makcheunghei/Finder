# 用 Finder MCP 編輯文字檔案

用 `read_file` 讀取原檔，再呼叫 `edit_file`，傳入讀到嘅 `expected_version` 或完整 SHA-256 `expected_hash`。如果同時傳入兩個值，兩個都要吻合。`old_str` 必須喺原檔恰好出現一次。

| 用法 | 結果及權限 |
| --- | --- |
| `"save_as": "/Drafts/edited.txt"` | 喺同一 Finder 來源建立新檔。需要原檔嘅 `finder:read` 同目的地嘅 `finder:create`，並符合兩個路徑當前嘅 Finder 權限。目的地資料夾須已存在，檔名必須未被佔用。回應嘅 `path`、`version`、`hash` 同 `size` 都指新檔。 |
| 省略 `save_as` | 條件式修改原檔。需要原檔嘅 `finder:read`、`finder:modify` 同 Finder 權限，來源亦須已加入 `mcp.exclusiveWriteSources`。 |

`save_as` 以已驗證嘅原檔內容建立副本，原檔會保留。副本按新檔全額計算配額。SMB／NFS 等有其他寫入者嘅來源亦可用此模式，前提係掛載支援由同一檔案系統內嘅私人暫存區執行原子、不覆蓋嘅 rename。Finder 喺發布前再檢查原檔版本。外部寫入者仍可獨立改動原檔。

遇到目的地撞名或者原檔版本改變，Finder 會回報 `CONFLICT`。核對現況後如要更改檔名或版本，請用新 `request_id` 提交。連線中斷時沿用原參數同原 `request_id`，Finder 會重新核對兩個路徑嘅權限後重播原結果。
