# Web Finder

Web Finder 是一個自託管檔案管理器。用瀏覽器、iPad 或 iPhone 登入同一部伺服器，就可以瀏覽資料夾、預覽文件同管理壓縮檔。伺服器受理複製工作後，即使關閉視窗，亦可以在另一部裝置跟進進度。

**0.10.0 · Build 23**　[下載 Web Finder](https://github.com/makcheunghei/Finder/releases/tag/v0.10.0) · [Docker 全新安裝](DEPLOY.md) · [從 0.9.0 遷移](docs/MIGRATION.md)

本版改用新的 Go 後端、JSON 設定檔及 SQLite 資料庫。**升級前請保留舊服務的設定、資料庫及檔案快照。** 新後端需要離線轉換舊資料，請勿將舊資料卷直接交給新映像啟動。

![網頁版以圖庫檢視預覽「山海之間.png」，左右顯示資料來源及檔案資料，底部有縮圖列與 Dock](docs/images/web.png)

## iPad 同 iPhone

兩端共用原生 SwiftUI App。iPad 提供側欄同資料夾分頁，iPhone 用單欄瀏覽。同一個帳戶亦可以喺系統「檔案」App 存取伺服器，或者由其他 App 將檔案分享到 Finder。

<p>
  <a href="docs/images/ipad.png"><img src="docs/images/ipad.png" alt="iPad 原生 App 橫向瀏覽工作室，側欄、兩個資料夾分頁及 Dock 一覽" width="560" align="top"></a>
  <a href="docs/images/iphone.png"><img src="docs/images/iphone.png" alt="iPhone 原生 App 以直向列表顯示同一個工作室資料夾" width="195" align="top"></a>
</p>

## 壓縮同解壓縮

在 Web、iPad 或 iPhone 選取同一來源的檔案或資料夾，從選單選擇壓縮，即可建立 ZIP。開啟「預覽壓縮檔」可以逐層瀏覽目錄、搜尋路徑，再決定解壓縮到哪裏。

| 想做的事 | 操作 |
| --- | --- |
| 先查看內容 | 可預覽 ZIP、RAR、7z、TAR、TAR.GZ 及 TGZ 的項目清單。搜尋只會篩選清單，解壓縮會處理整個壓縮檔。 |
| 將檔案分開存放 | 例如開啟 `相片.tar.gz`，選「解壓縮至『相片』」便會建立資料夾。 |
| 放入現有資料夾 | 選「解壓縮至目前位置」，或用「選擇位置…」指定可寫入的目的地。 |

預覽需要來源的讀取及下載權限，建立 ZIP 或解壓縮亦需要目的地的新增權限。加密、損壞、超出限制或使用不支援編碼的壓縮檔可能無法處理。預覽只列出目錄及檔案資料，解壓縮時仍可能遇到資料錯誤。

## 預覽同檔案操作

- **文件預覽**可在獨立視窗開啟 PDF 或文字檔。點回資料夾後，可從 Dock 返回文件。
- **檔案工作**由後端執行。同一帳戶可跨裝置查看進度，為支援的操作暫停、繼續、取消或重試。
- **回收筒**支援批次還原，撞名時可改名或改選位置。管理員可為每個帳戶設定可見資料夾及讀寫權限。

<details>
  <summary>查看網頁版 PDF 預覽</summary>

![網頁版在獨立視窗打開兩頁的工作室手冊，下方 Dock 可切回資料夾](docs/images/preview.png)

</details>

## MCP 連接

MCP 預設停用。管理員啟用 HTTPS `/mcp` 後，帳戶可以用 Finder OAuth 或個人 Token 授權客戶端搜尋、讀檔或提交檔案工作。每次操作均受授權範圍同帳戶現有權限限制。升級時請核對原有資源網址及客戶端協定版本。

[設定 MCP](docs/mcp/SETUP.md) · [客戶端相容版本](docs/mcp/CLIENTS.md) · [OAuth](docs/mcp/OAUTH.md) · [個人 Token](docs/mcp/TOKEN.md) · [壓縮及其他背景工作](docs/mcp/JOBS.md)

## 下載內容

自託管需要部署包及符合主機架構的 Linux 映像。iPhone／iPad 共用同一個原生專案，發行的 IPA 未簽署，安裝前須自行簽署。下載後可用同一版本的 `SHA256SUMS` 核對檔案。

[發行檔案及原始碼索引](docs/SOURCE.md) · [原生 App 專案](apps/apple/README.md) · [Web 建置](frontend-finder/README.md)

## GPLv3 範圍、學習用途及版權責任

**本專案供學習及技術分享，請勿用作牟利。** 這是作者的使用呼籲。GPLv3 容許商業使用及收費分發，接收者可按授權條款行使這些權利。[GPLv3 全文](LICENSE)

| 內容 | 適用範圍 |
| --- | --- |
| 專案原創部分 | Web 前端、iPhone／iPad App 與擴充功能、Go 後端、建置腳本及專案文件採用 **GNU GPL 第 3 版（GPL-3.0-only）**。整合後的涵蓋程式亦按 GPLv3 分發。 |
| 第三方元件 | 隨包提供的 macOS 圖示、程式庫、字型及其他第三方內容依各自適用的條款使用。個別來源及授權見[第三方說明](THIRD-PARTY.md)及[版權聲明](NOTICE)。 |
| 商標、平台及使用者檔案 | Apple、Finder、macOS、iPhone、iPad 等商標及平台資產歸相應權利人所有。檔案經本服務上傳、儲存或分享，原有版權和授權照樣適用。使用者須自行取得其用途所需的許可，並就其加入、使用或再分發的第三方內容自行承擔責任。 |

如分發涵蓋程式的修改版，須保留適用聲明、標示改動，並依 GPLv3 授予接收者相同權利。分發涵蓋程式的執行檔或 Docker 映像時，須按 GPLv3 第 6 條提供該版本對應的原始碼。[v0.10.0 原始碼](https://github.com/makcheunghei/Finder/tree/v0.10.0)

Web Finder 是獨立社群專案，與 Apple 並無隸屬、合作或認可關係。軟件按現狀提供。在適用法律容許的範圍內，作者及貢獻者不提供任何保證，亦不就使用軟件引致的資料遺失或其他損失承擔責任。依法必須承擔的責任仍然適用。[GPLv3 第 15 至 17 條](https://opensource.org/license/gpl-3.0)
