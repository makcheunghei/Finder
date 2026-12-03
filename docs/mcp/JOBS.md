# Finder MCP 背景工作與永久清理

複製、搬移、移入回收筒同還原會回傳 `job_id`。保存提交時嘅 `request_id`，等連線中斷後可以用原 UUID 重試。用 `get_job_status` 查看進度、逐項結果同 `actions`，亦可以用 `list_jobs` 搵返工作。

## 控制工作

- **取消**　先向用戶確認要停止未完成部分。已提交嘅項目會保留，可以從逐項結果核對。
- **重做**　先向用戶交代邊啲未完成項目要由頭處理。已完成嘅項目會保留。可由儲存位置繼續時，使用 `resume`。
- **撞名**　將目前 `conflict.choices` 顯示畀用戶，由用戶明確揀一項。以 `resolve` 提交所揀嘅 `choice` 同目前 `conflict.token`。用戶有明確揀選時先啟用 `apply_all`，適用於同一工作內同類嘅撞名。收到 `CONFLICT` 就重新查詢工作。
- **復原刪除**　工作有 `undo` 操作時，可用同一 Finder 帳戶、具備相應讀取及建立權限嘅 client 提交。Finder 以發起復原嘅 grant 驗權，建立獨立還原工作。用 `restore_job_id` 跟進。

## 在 Finder 確認永久清理

1. 用 `list_trash` 取得要清理嘅 `trash_id`。
2. 呼叫 `delete_item`，設定 `permanent: true` 同 `dry_run: true`，並喺 `items` 列出每個 `trash_id`。結果包含項目清單同 `confirmation_url`。
3. 請用戶喺同一 Finder 網站開啟 `confirmation_url`，以提交預覽嘅 Finder 帳戶登入 Web。核對清單後按「確認永久清理」，再將頁面上嘅確認識別碼交畀 MCP client。
4. 用同一份 `items` 再呼叫 `delete_item`，設定 `permanent: true`，加入 `confirmation_id` 同新 UUID `request_id`。取得 `job_id` 後以 `get_job_status` 查詢逐項結果。

預覽起計五分鐘內有效，確認只可用嚟受理一次工作。目標發生變更、確認過期，或者缺少確認時，重新預覽並請用戶再核對。受理後遇到連線中斷，可以用完全相同嘅參數同原 `request_id` 重試。
