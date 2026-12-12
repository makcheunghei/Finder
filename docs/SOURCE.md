# 0.10.0 · Build 23 發行檔案及原始碼

[GitHub 發行頁](https://github.com/makcheunghei/Finder/releases/tag/v0.10.0) · [v0.10.0 原始碼標籤](https://github.com/makcheunghei/Finder/tree/v0.10.0) · [部署指南](../DEPLOY.md)

## 選擇下載檔案

| 用途 | 發行檔案 |
| --- | --- |
| 取得 Compose 及 JSON 設定範本 | [Finder-0.10.0-deploy.zip](https://github.com/makcheunghei/Finder/releases/download/v0.10.0/Finder-0.10.0-deploy.zip) |
| Linux x86-64 主機 | [web-finder-0.10.0-linux-amd64.tar.gz](https://github.com/makcheunghei/Finder/releases/download/v0.10.0/web-finder-0.10.0-linux-amd64.tar.gz) |
| Linux ARM64 主機 | [web-finder-0.10.0-linux-arm64.tar.gz](https://github.com/makcheunghei/Finder/releases/download/v0.10.0/web-finder-0.10.0-linux-arm64.tar.gz) |
| iPhone／iPad 共用的未簽署 App，安裝前須自行簽署 | [Finder-0.10.0-B23-unsigned.ipa](https://github.com/makcheunghei/Finder/releases/download/v0.10.0/Finder-0.10.0-B23-unsigned.ipa) |
| 單獨取得原生 App 專案 | [Finder-0.10.0-B23-iOS-source.zip](https://github.com/makcheunghei/Finder/releases/download/v0.10.0/Finder-0.10.0-B23-iOS-source.zip) |
| 完整專案、建置資料及 P5 遷移工具 | [Finder-0.10.0-source.tar.gz](https://github.com/makcheunghei/Finder/releases/download/v0.10.0/Finder-0.10.0-source.tar.gz) |
| 對應的第三方依賴原始碼 | [Finder-0.10.0-dependency-source.tar.gz](https://github.com/makcheunghei/Finder/releases/download/v0.10.0/Finder-0.10.0-dependency-source.tar.gz) |
| 核對下載檔案 | [SHA256SUMS](https://github.com/makcheunghei/Finder/releases/download/v0.10.0/SHA256SUMS) |

## 從原始碼查閱各部分

- **伺服器**　[Dockerfile](../Dockerfile) 是映像建置入口。新 Go 後端從 [backend/cmd/finder](../backend/cmd/finder) 啟動，使用 `-config` 讀取 JSON，透過 `-web-dist` 提供另行建置的 Web 資產。Go 依賴見 [go.mod](../backend/go.mod) 及 [go.sum](../backend/go.sum)。
- **Web**　[前端建置說明](../frontend-finder/README.md)涵蓋 TypeScript、React 及 PDF.js。依賴版本見 [package-lock.json](../frontend-finder/package-lock.json)，多尺寸圖示及工具列圖集見 [apple-icons](../frontend-finder/public/apple-icons)。
- **iPhone／iPad**　[原生 App](../apps/apple/README.md)、File Provider 及分享擴充功能共用 `apps/apple/WebFinder.xcodeproj`。使用 Xcode 的 Apple 平台 SDK 建置。原生圖稿見 [Assets.xcassets](../apps/apple/FinderApp/Assets.xcassets)。
- **升級**　[遷移工具](../tools/rewrite/p5/)配合同版後端的 [SQLite 結構](../backend/internal/store/migrations/)使用。保留完整目錄結構，按[離線遷移指南](MIGRATION.md)處理舊資料庫。

[專案授權](../LICENSE) · [第三方元件](../THIRD-PARTY.md) · [版權聲明](../NOTICE) · [圖稿說明](../frontend-finder/ARTWORK.md)
