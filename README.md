# Web Finder

Web Finder 是一個自託管檔案管理器。在瀏覽器、iPad 或 iPhone 登入同一部伺服器，就可以瀏覽資料夾、預覽文件，同埋跟進檔案工作。複製途中關閉視窗，工作仍會由伺服器繼續執行。

[下載 Web Finder](https://github.com/makcheunghei/Finder/releases/latest) · [Docker 部署教學](DEPLOY.md)

![網頁版以圖庫檢視預覽「山海之間.png」，左右顯示資料來源及檔案資料，底部有縮圖列與 Dock](docs/images/web.png)

## iPad 同 iPhone

兩端共用原生 SwiftUI App。iPad 提供側欄同資料夾分頁，iPhone 用單欄瀏覽。同一個帳戶亦可以喺系統「檔案」App 存取伺服器，或者由其他 App 將檔案分享到 Finder。

<p>
  <a href="docs/images/ipad.png"><img src="docs/images/ipad.png" alt="iPad 原生 App 橫向瀏覽工作室，側欄、兩個資料夾分頁及 Dock 一覽" width="560" align="top"></a>
  <a href="docs/images/iphone.png"><img src="docs/images/iphone.png" alt="iPhone 原生 App 以直向列表顯示同一個工作室資料夾" width="195" align="top"></a>
</p>

## 預覽同檔案操作

- **文件預覽**可在獨立視窗開啟 PDF 或文字檔。點回資料夾後，可從 Dock 返回文件。
- **檔案工作**由後端執行。同一帳戶可跨裝置查看進度，為支援的操作暫停、繼續、取消或重試。
- **回收筒**支援批次還原，撞名時可改名或改選位置。管理員可為每個帳戶設定可見資料夾及讀寫權限。

<details>
  <summary>查看網頁版 PDF 預覽</summary>

![網頁版在獨立視窗打開兩頁的工作室手冊，下方 Dock 可切回資料夾](docs/images/preview.png)

</details>

## MCP 連接

Finder 可透過 HTTPS `/mcp` 連接支援 MCP 嘅客戶端。Finder 帳戶可以用 OAuth 授權，或者建立個人 Token，並按需要收窄客戶端可執行嘅操作。每次請求均套用該帳戶當前嘅檔案同來源權限。MCP 預設停用。[設定 Finder MCP](docs/mcp/SETUP.md) · [OAuth](docs/mcp/OAUTH.md) · [個人 Token](docs/mcp/TOKEN.md)

## 下載內容

發行頁提供 Docker 映像、部署包、通用 iPhone／iPad 原始碼、未簽署 IPA，以及對應的第三方原始碼。每個下載檔案的 SHA-256 都列在同頁的 `SHA256SUMS`。[發行檔案](https://github.com/makcheunghei/Finder/releases/latest) · [原生 App 專案](apps/apple/README.md) · [原始碼索引](docs/SOURCE.md)

## GPLv3 範圍、學習用途及版權責任

**本專案供學習及技術分享，請勿用作牟利。** 這是作者的使用呼籲。GPLv3 容許商業使用及收費分發，接收者可按授權條款行使這些權利。[GPLv3 全文](LICENSE)

| 內容 | 適用範圍 |
| --- | --- |
| 專案原創部分 | Web 前端、iPhone／iPad App 與擴充功能、後端新增程式、建置腳本及專案文件採用 **GNU GPL 第 3 版（GPL-3.0-only）**。整合後的涵蓋程式亦按 GPLv3 分發。 |
| 上游程式及第三方元件 | File Browser／FileBrowser Quantum 原有部分保留 Apache-2.0 授權及署名。隨包提供的 macOS 圖示、其他程式庫、字型及系統套件依各自適用的條款使用。個別來源及授權見[第三方說明](THIRD-PARTY.md)及[版權聲明](NOTICE)。 |
| 商標、平台及使用者檔案 | Apple、Finder、macOS、iPhone、iPad 等商標及平台資產歸相應權利人所有。檔案經本服務上傳、儲存或分享，原有版權和授權照樣適用。使用者須自行取得其用途所需的許可，並就其加入、使用或再分發的第三方內容自行承擔責任。 |

如分發涵蓋程式的修改版，須保留適用聲明、標示改動，並依 GPLv3 授予接收者相同權利。分發涵蓋程式的執行檔或 Docker 映像時，須按 GPLv3 第 6 條提供該版本對應的原始碼。v0.9.0 的 IPA 及 Docker 映像對應下列原始碼標籤。[v0.9.0 原始碼](https://github.com/makcheunghei/Finder/tree/v0.9.0)

Web Finder 是獨立社群專案，與 Apple 並無隸屬、合作或認可關係。軟件按現狀提供。在適用法律容許的範圍內，作者及貢獻者不提供任何保證，亦不就使用軟件引致的資料遺失或其他損失承擔責任。依法必須承擔的責任仍然適用。[GPLv3 第 15 至 17 條](https://opensource.org/license/gpl-3.0)
