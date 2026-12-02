# Web 圖稿及授權

工具列使用鎖定版本的 `lucide-react` 圖示。資料夾、文件及 Dock 優先共用 Apple 版資產目錄內的 `File-*.imageset/icon.png`。這批圖稿由本專案原創，以 GPL-3.0-only 授權，可以從繪圖原始碼重新產生。[原生圖稿原始碼](../apps/apple/Artwork/render.swift)

Web 建置會按檔案類別從 Lucide 產生本地 SVG。如果單獨建置前端或個別 PNG 載入失敗，介面及拖放預覽可繼續顯示對應圖示。圖示選擇、用色及尺寸見 [tools/file-artwork.mjs](tools/file-artwork.mjs)。

Lucide 使用 ISC 授權，源自 Feather 的部分形狀使用 MIT 授權。發佈 Web 資產時須一併保留兩份上游聲明。建置會將上游授權全文複製到成品的 `licenses/lucide-react.txt`。[隨附授權及作者聲明](licenses/lucide-react.txt)

網頁 favicon 是為公開版繪製的原創向量圖，以 GPL-3.0-only 授權。建置時會從同一份 SVG 產生伺服器圖示端點所需的 PNG。[favicon 原始碼](public/img/icons/favicon.svg)

PDF 預覽使用鎖定版本的 PDF.js。建置會複製其授權，並將字型、CMap、色彩描述檔及 WebAssembly 的附帶聲明保留在各自資源目錄。React、React DOM 及 Scheduler 的授權亦隨成品提供。
