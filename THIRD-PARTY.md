# 第三方版權與來源

Web Finder 採用 GPL-3.0-only 分發專案原創部分及整合後的涵蓋程式。第三方作者保留其作品的版權和各自給予的授權。權利人名稱、商標、平台 SDK 及使用者自行加入的內容，均按其各自適用的條款處理。[專案授權](LICENSE) · [版權聲明](NOTICE)

| 部分 | 來源及條款 |
| --- | --- |
| 伺服器 | 0.10.0 改用重寫的 Go 伺服器。歷史 File Browser 及 FileBrowser Quantum 署名見 [NOTICE](NOTICE) 及 [Apache-2.0](LICENSES/Apache-2.0.txt)。 |
| Go 程式庫 | 版本見 `backend/go.mod` 及 `go.sum`。映像中的 `/usr/share/licenses/web-finder/` 包含連結元件及授權，涵蓋 SQLite、WebAuthn、RAR 解碼器 rardecode/v2、LZMA/LZMA2 解碼器 ulikunitz/xz 及其依賴。 |
| React、React DOM、Scheduler | MIT。確實版本見前端 lockfile。[React](https://github.com/facebook/react) |
| Lucide 圖示 | Lucide 使用 ISC，承襲自 Feather 的部分使用 MIT。兩者的署名及條文隨網頁元件一併提供。[Lucide 授權](https://lucide.dev/license) |
| PDF 預覽 | Mozilla PDF.js 採用 Apache-2.0。隨附的字型、字元對照表、色彩設定及 WebAssembly 解碼器按各自隨附的授權使用。[PDF.js 原始碼](https://github.com/mozilla/pdf.js) |
| Linux 容器 | 使用空白基底，包含靜態連結的 Finder 執行檔、Web 資產及授權。 |
| macOS 原圖及原生平台 | 網頁、iPhone、iPad 及 Dock 所用的 Finder、資料夾與檔案類型圖像，取自 macOS Finder、AppKit、CoreTypes 及相應檔案類型提供者。網頁工具列使用原有的符號圖集。發佈者已確認具備將這批原圖隨公開原始碼、Docker 映像及 IPA 再分發的授權。圖像及商標權利歸各權利人，其後使用依原有適用條款處理。SwiftUI、UIKit、File Provider、PDFKit 及執行時系統符號由 Apple 平台提供。[Apple 開發者條款](https://developer.apple.com/support/terms/) |

## 使用其他受版權保護的內容

請先確認你有權加入、儲存、展示或再分發相關內容，並遵守作者的授權、署名及其他法定要求。若你自行上傳文件、換上其他圖像、嵌入字型或把修改版提供給其他人，你須就這些行為自行承擔責任。本專案可授出的權利以其有權授權的內容為限。

本專案供學習及技術分享，作者呼籲請勿用作牟利。GPLv3 仍然容許商業使用及收費分發。軟件的無保證及責任限制依 GPLv3 第 15 至 17 條及適用法律處理。[GPLv3 全文](LICENSE)
