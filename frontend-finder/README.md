# Web Finder 前端 · 0.10.0 Build 23

Web 介面使用 React 及 TypeScript。Go 伺服器讀取建置完成的目錄，為頁面加入資產網址及載入腳本所需的設定。要直接使用打包好的服務，請看 [Docker 部署指南](../DEPLOY.md)。

## 建置 Web

保留完整專案目錄及隨附的 Apple 圖稿。在 `frontend-finder` 使用 Node.js 24 執行以下指令。`npm run build` 會先執行 TypeScript 型別檢查，再由 Vite 及 `build-shell.mjs` 產生頁面範本、腳本、樣式和 PDF.js 資產。

```sh
npm ci &&
npm run build
```

輸出位於 `../backend/internal/web/dist`。請透過 Finder 伺服器載入頁面。建置所用的檔案圖示、工具列圖集及授權見[圖稿說明](ARTWORK.md)。

## 在本機配合 Go 後端

以下例子適用於 macOS 或 Linux，使用 Go 1.27、Bash 及全新的臨時目錄。從 `frontend-finder` 執行，保留顯示的目錄路徑以便停機後自行清理。

```bash
demo=$(mktemp -d) &&
printf 'Finder demo: %s\n' "$demo" &&
mkdir "$demo/state" "$demo/files" &&
cat > "$demo/finder.json" <<EOF
{
  "listen": "127.0.0.1:8080",
  "baseURL": "/",
  "database": "$demo/state/finder.sqlite",
  "bootstrapAdmin": {"username": "admin", "passwordEnv": "FINDER_BOOTSTRAP_PASSWORD"},
  "sources": [{"name": "Demo", "files": "$demo/files", "trash": "$demo/trash"}]
}
EOF
IFS= read -r -s -p 'Demo admin password: ' FINDER_BOOTSTRAP_PASSWORD
printf '\n'
(
  export FINDER_BOOTSTRAP_PASSWORD
  cd ../backend &&
  go run ./cmd/finder -config "$demo/finder.json" -web-dist "$PWD/internal/web/dist"
)
unset FINDER_BOOTSTRAP_PASSWORD
```

在 [本機 Finder](http://127.0.0.1:8080/) 用 `admin` 登入。範例只提供 `Demo` 來源，MCP 維持停用。按 Control-C 停止服務。

## 瀏覽器測試

完成 Web 建置後，在 `frontend-finder` 執行以下指令。測試會編譯 Go 後端，在本機子路徑啟動臨時服務，以 Chromium 和 WebKit 檢查工具列、原有圖示、圖示載入失敗時的後備圖示及兩頁 PDF 預覽。

```sh
npx playwright install chromium webkit &&
npm run test:smoke
```

可用 `FINDER_TEST_BINARY` 指定已編譯的同版伺服器，用 `CHROME_BINARY` 指定本機 Chromium。另有三個測試需要自行準備本機測試帳戶。下列環境變數填寫測試用 JSON 檔案的路徑，請勿提交憑證。

| 測試 | 環境變數 | 所需欄位 |
| --- | --- | --- |
| `tests/account-avatar.mjs` | `FINDER_QA_CONFIG` | `base`、`writer`、`reader`。兩個帳戶各提供 `user` 及 `password`，初始頭像使用姓名縮寫。 |
| `tests/biometric-accounts.mjs` | `FINDER_AUTH_QA` | 同上，使用兩個可用密碼登入的臨時帳戶。 |
| `tests/session-scope-refresh.mjs` | `FINDER_SCOPE_QA` | `base`、`admin`（`user`、`password`）、`source`、`path` 及 `document`。測試會建立臨時帳戶並更改其存取範圍。 |

## 手動驗證壓縮檔

1. 在 `Demo` 建立一個資料夾，放入文字檔和兩頁 PDF。檢查清單圖示及 PDF 的兩頁預覽，從 Dock 切回資料夾。
2. 選取資料夾並壓縮成 ZIP。在工作完成後打開「預覽壓縮檔」，進入子目錄，搜尋文字檔的名稱。
3. 保留搜尋條件，選擇解壓縮至新資料夾。核對文字檔及 PDF 都存在，原本的 ZIP 仍可開啟。
4. 用「選擇位置…」指定另一個空資料夾。查看工作進度並核對目的地內容。

壓縮檔副檔名判斷見 `src/api.ts`，預覽清單及位置選擇見 `src/ArchivePreview.tsx`，工作提交見 `src/FinderWindow.tsx`。伺服器負責列出內容、驗權及執行壓縮和解壓縮。
