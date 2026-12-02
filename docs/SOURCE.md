# v0.8.2 對應原始碼

本頁對應 GitHub Release `v0.8.2` 的 Linux amd64／arm64 Docker 映像及未簽署的 iPhone／iPad IPA。下載頁同時提供 Git 標籤的完整原始碼（Source code）、原生 App 原始碼及 `Finder-0.8.2-dependency-source.tar.gz`。這些檔案均可匿名下載。[同版本發行檔案](https://github.com/makcheunghei/Finder/releases/tag/v0.8.2)

| 想檢視的部分 | 可取得的內容 |
| --- | --- |
| Web Finder | 版本標籤包含 Go 後端、TypeScript 前端、Swift 用戶端、隨附的原圖、Xcode 專案、Dockerfile 和建置腳本。主程式、File Provider 及分享擴充功能使用同一套 Apple 專案。[v0.8.2 完整原始碼](https://github.com/makcheunghei/Finder/tree/v0.8.2) |
| Linux 映像所連結的 Go 程式庫 | 依賴原始碼包的 `go/` 目錄收錄兩個發行架構實際使用的套件原始檔及授權文字。`go/modules.json` 列出各模組與版本，亦提供包含其他平台、測試及建置資料的完整上游模組 ZIP 位址。可用專案的 `backend/go.sum` 及 `go mod verify` 核對依賴。[Go 工具鏈原始碼](https://go.dev/dl/go1.27.3.src.tar.gz) |
| 瀏覽器程式庫 | `web/` 收錄 React、React DOM、Scheduler、Lucide、PDF.js 及 Go 服務內嵌 Swagger UI 的對應原始檔及授權。各目錄的 `UPSTREAM.json` 記錄原始碼 commit、完整上游封存檔位址及 SHA-256。PDF.js 的 `external/` 亦附解碼器、字型及色彩設定的來源和建置資料。[Swagger UI 固定版本](https://github.com/swagger-api/swagger-ui/tree/118ea1329c0948f4f7d5aa6a7776a11c84df5b13) |
| Alpine Linux 套件 | `alpine/packages.json` 列出映像內的 APK 名稱、版本、授權及配方 commit。各來源目錄附該版本的 APKBUILD、修補程式及對應來源檔案，包括 BusyBox 等獨立執行的工具。可以按 APKBUILD 內的 SHA-512 核對下載來源。[Alpine 建置配方](https://gitlab.alpinelinux.org/alpine/aports) |

Docker 的建置入口是版本標籤根目錄的 `Dockerfile`，行動端入口是 `apps/apple/WebFinder.xcodeproj`。原生圖示可在 `apps/apple/FinderApp/Assets.xcassets` 查看，網頁多尺寸圖示和工具列圖集位於 `frontend-finder/public/apple-icons`。行動端使用 Xcode 提供的 Apple 平台 SDK。[建置及部署](../DEPLOY.md) · [原生 App 說明](../apps/apple/README.md) · [第三方授權](../THIRD-PARTY.md)

發行映像以 `CGO_ENABLED=0` 建置，瀏覽器使用 PDF.js 預覽 PDF。如果自行以 `mupdf` build tag 重建，可選的 go-fitz／MuPDF 整合另涉及其 AGPLv3 或適用的商業授權。Swagger UI 及其內嵌套件的版權聲明可直接在程式碼庫查閱。[go-fitz 的授權](https://github.com/gen2brain/go-fitz/blob/v1.28.3/COPYING) · [Swagger UI 來源及聲明](../packaging/swagger-ui/PROVENANCE)
