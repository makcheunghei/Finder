# Web Finder · iPhone 及 iPad

這個原生 SwiftUI App 可連接自託管的 Web Finder 伺服器。首次開啟時，在「伺服器」輸入自己的 HTTPS 網址，再以 Finder 帳戶登入。網址如包含子路徑，請一併填寫。

- **iPad** 提供側欄、資料夾分頁、Dock、鍵盤快捷鍵及文件預覽。
- **iPhone** 使用單欄導覽，同一個帳戶可以繼續查看檔案及後端工作進度。
- **與系統整合**可透過「檔案」App 存取伺服器，亦可在其他 App 的分享選單使用「儲存到 Finder」。

## 原始碼

以 Xcode 開啟 `WebFinder.xcodeproj`，選擇 `WebFinder` scheme。專案包括主程式、File Provider 及分享擴充功能。隨附的 `project.yml` 可供 XcodeGen 重新產生專案。發行頁另有獨立原始碼 ZIP 及未簽署 IPA。[發行檔案](https://github.com/makcheunghei/Finder/releases/latest)

## 圖示及授權

原創圖示的繪圖程式位於 `Artwork/render.swift`。本專案原創程式及圖稿採用 GPL-3.0-only。Apple 系統框架及第三方元件各自沿用原有條款。完整授權、署名及使用者內容責任列於完整程式碼庫及原始碼 ZIP 隨附的 `LICENSE`、`NOTICE` 同 `THIRD-PARTY.md`。[第三方說明](https://github.com/makcheunghei/Finder/blob/main/THIRD-PARTY.md)
