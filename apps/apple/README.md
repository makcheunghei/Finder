# Web Finder 0.9.0（Build 17）· iPhone 及 iPad

這個 Universal SwiftUI App 可連接自託管的 Web Finder 伺服器，支援檔案瀏覽、分頁、Dock、文件預覽、Files 檔案供應器及「儲存到 Finder」分享功能。首次開啟時，請輸入自己的伺服器網址及帳戶。

原始碼包含 `WebFinder.xcodeproj` 及 `project.yml`。發行檔案為 `Finder-0.9.0-B17-iOS-source.zip` 及未簽署的 `Finder-0.9.0-B17-unsigned.ipa`。

伺服器啟用 Finder MCP 後，可喺原生 App 嘅帳戶管理建立個人 Token，同埋查看或撤銷個人 Token 及 OAuth 授權。客戶端首次請求 OAuth 授權時，仍由 Finder 網頁顯示同意畫面。[個人 Token](../../docs/mcp/TOKEN.md) · [OAuth](../../docs/mcp/OAUTH.md)

## 圖稿及授權

此版本隨附原版 macOS Finder、資料夾及檔案類型圖示。macOS 圖稿及相關商標的權利歸 Apple 及各自的第三方權利人所有。GPL-3.0-only 適用於本專案原創程式部分。完整授權及第三方署名見套件隨附的 `LICENSE`、`NOTICE` 及 `THIRD-PARTY.md`。
