# Web Finder

Web 介面以 React 及 TypeScript 編寫，由 Go 伺服器提供。在本目錄使用 Node.js 24 執行以下指令。建置輸出位於 `../backend/internal/web/dist`。

```sh
npm ci
npm run typecheck
npm run build
```

預設建置會讀取同一份專案的原生檔案圖稿。單獨建置前端時，各類檔案會使用本地 Lucide SVG。[圖稿來源及授權](ARTWORK.md)

## 瀏覽器驗證

建置後執行以下指令。測試會編譯本機 Go 後端，在 loopback 的子路徑啟動 Finder，並建立臨時帳戶、資料夾及兩頁 PDF。Chromium 和 WebKit 分別檢查工具列、各類檔案圖示、圖片載入失敗時的 SVG，以及兩頁 PDF 的文字和實際繪製結果。完成後會清理臨時檔案。

```sh
npx playwright install chromium webkit
npm run test:smoke
```

如已編譯後端，可用 `FINDER_TEST_BINARY` 指定 Finder 執行檔。要使用已安裝的 Chromium 瀏覽器，可設定 `CHROME_BINARY`。

另有三項適用於自設 loopback 測試帳戶的整合測試。Fixture 是本機 JSON 檔，由執行者自行建立。

| 測試 | Fixture 環境變數 | 所需資料 |
|---|---|---|
| `tests/account-avatar.mjs` | `FINDER_QA_CONFIG` | `base`、`writer`、`reader`；兩個帳戶各提供 `user` 和 `password`，初始頭像須是姓名縮寫。 |
| `tests/biometric-accounts.mjs` | `FINDER_AUTH_QA` | 同上；使用兩個可用密碼登入的臨時帳戶。 |
| `tests/session-scope-refresh.mjs` | `FINDER_SCOPE_QA` | `base`、`admin`（`user`、`password`）、`source`、`path` 和 `document`。測試建立臨時用戶，再驗證權限改變後的文件存取。 |
