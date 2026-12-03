# 第三方版權與來源

Web Finder 採用 GPL-3.0-only 分發專案原創部分及整合後的涵蓋程式。第三方作者保留其作品的版權和各自給予的授權。權利人名稱、商標、平台 SDK 及使用者自行加入的內容，均按其各自適用的條款處理。[專案授權](LICENSE) · [版權聲明](NOTICE)

| 部分 | 來源及條款 |
| --- | --- |
| Go 伺服器的上游基礎 | File Browser 及 FileBrowser Quantum。此版本以 Quantum `v2.1.0-stable` 為基礎，保留上游 Apache-2.0 授權、版權及署名。改動包括檔案工作、回收筒、帳戶與裝置存取，以及新 Web 用戶端整合。[上游版本](https://github.com/gtsteffaniak/filebrowser/tree/487e52ab777ee0bc603e18bc895159638564b473) · [上游授權原文](LICENSES/Apache-2.0.txt) |
| 其他 Go 程式庫 | 版本由 `backend/go.mod` 及 `go.sum` 固定。發行映像的 `/usr/share/licenses/web-finder/` 列出建置所用的元件及其授權。下列子套件另有授權文字。[go-jose JSON](docs/third-party/github.com/go-jose/go-jose/v4/json/LICENSE) · [secp256k1](docs/third-party/github.com/go-webauthn/x/crypto/secp256k1/LICENSE) · [revoke](docs/third-party/github.com/go-webauthn/x/revoke/LICENSE) · [imaging APNG](docs/third-party/github.com/kovidgoyal/imaging/apng/LICENSE) |
| MCP JSON Schema 驗證 | `github.com/santhosh-tekuri/jsonschema/v6` v6.0.3，Apache-2.0。[上游授權原文](docs/third-party/github.com/santhosh-tekuri/jsonschema/v6/LICENSE) |
| React、React DOM、Scheduler | MIT。確實版本見前端 lockfile。[React](https://github.com/facebook/react) |
| Lucide 圖示 | Lucide 使用 ISC，承襲自 Feather 的部分使用 MIT。兩者的署名及條文隨網頁元件一併提供。[Lucide 授權](https://lucide.dev/license) |
| PDF 預覽 | Mozilla PDF.js 採用 Apache-2.0。隨附的字型、字元對照表、色彩設定及 WebAssembly 解碼器按各自隨附的授權使用。[PDF.js 原始碼](https://github.com/mozilla/pdf.js) |
| Linux 容器 | Alpine Linux 由各自獨立授權的套件組成。映像的 APK 資料庫記錄套件、版本、來源及授權。套件的來源、建置配方與修補程式由 Alpine 提供。[Alpine 套件](https://pkgs.alpinelinux.org/packages) · [建置配方](https://gitlab.alpinelinux.org/alpine/aports) · [來源封存檔](https://distfiles.alpinelinux.org/distfiles/) |
| macOS 原圖及原生平台 | 網頁、iPhone、iPad 及 Dock 所用的 Finder、資料夾與檔案類型圖像，取自 macOS Finder、AppKit、CoreTypes 及相應檔案類型提供者。網頁工具列使用原有的符號圖集。發佈者已確認具備將這批原圖隨公開原始碼、Docker 映像及 IPA 再分發的授權。圖像及商標權利歸各權利人，其後使用依原有適用條款處理。SwiftUI、UIKit、File Provider、PDFKit 及執行時系統符號由 Apple 平台提供。[Apple 開發者條款](https://developer.apple.com/support/terms/) |

## 使用其他受版權保護的內容

請先確認你有權加入、儲存、展示或再分發相關內容，並遵守作者的授權、署名及其他法定要求。若你自行上傳文件、換上其他圖像、嵌入字型或把修改版提供給其他人，你須就這些行為自行承擔責任。本專案可授出的權利以其有權授權的內容為限。

本專案供學習及技術分享，作者呼籲請勿用作牟利。GPLv3 仍然容許商業使用及收費分發。軟件的無保證及責任限制依 GPLv3 第 15 至 17 條及適用法律處理。[GPLv3 全文](LICENSE)
