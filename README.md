# Web Finder

Web Finder 是可自行託管的檔案管理器。用瀏覽器、iPhone 或 iPad 登入同一個帳戶，就可以存取獲授權的資料夾。檔案複製、搬移及移到回收筒由伺服器執行，關閉進度視窗後亦可在另一部裝置繼續查看。

## 下載及部署

**第一次部署**，從發行頁下載部署包和符合 Docker 主機架構的映像。部署包已有 Compose 設定、Caddy 範例、首次登入及備份步驟。Apple silicon 和其他 64 位元 ARM 主機選 `arm64`，Intel 或 AMD 主機選 `amd64`。[下載 v0.8.1](https://github.com/makcheunghei/Finder/releases/tag/v0.8.1) · [部署教學](DEPLOY.md)

| 用途 | 檔案或目錄 |
| --- | --- |
| Docker 部署設定及教學 | `Finder-0.8.1-deploy.zip` |
| Linux Docker 映像 | `web-finder-0.8.1-linux-amd64.tar.gz` 或 `web-finder-0.8.1-linux-arm64.tar.gz` |
| 自行建置或簽署 iPhone／iPad App | [Xcode 原始碼及簽署教學](apps/apple/README.md)，亦有獨立的 `Finder-0.8.1-B15-iOS-source.zip` |
| 已編譯的 iPhone／iPad App | `Finder-0.8.1-B15-unsigned.ipa`，安裝到真機前需要自行簽署 |
| 查閱發行版本所用的第三方原始碼 | `Finder-0.8.1-dependency-source.tar.gz`，附版本、來源及授權。[原始碼索引](docs/SOURCE.md) |
| 核對下載的檔案 | 發行頁的 `SHA256SUMS` |

## 功能

- 以圖像、列表、直欄或圖庫瀏覽檔案。網頁和 iPad 的 Dock 可切換資料夾分頁。PDF 和文字檔可在獨立預覽視窗打開。
- 跨裝置查看工作進度。支援的工作可暫停、繼續、取消及在失敗後重試。回收筒支援還原、批次還原及撞名時選擇新名稱或位置。
- 管理員可按帳戶設定可見資料夾、讀寫權限及回收筒保留期。原生 App 可從系統「檔案」存取伺服器，亦支援從其他 App 分享檔案至 Finder。

## 從原始碼建置

從專案根目錄執行以下指令可建置 Docker 映像，再使用部署教學內的 Compose 設定。原生 App 使用 `apps/apple/WebFinder.xcodeproj` 內的 `WebFinder` scheme。

```sh
git clone --branch v0.8.1 --depth 1 https://github.com/makcheunghei/Finder.git
cd Finder
docker build --build-arg FINDER_VERSION=0.8.1 --build-arg FINDER_REVISION="$(git rev-parse HEAD)" -t web-finder:0.8.1 .
cd deploy/self-hosted
docker compose up -d --wait
```

## GPLv3 範圍、學習用途及版權責任

**本專案供學習及技術分享，請勿用作牟利。** 這是作者的使用呼籲。GPLv3 容許商業使用及收費分發，接收者可按授權條款行使這些權利。[GPLv3 全文](LICENSE)

| 內容 | 適用範圍 |
| --- | --- |
| 專案原創部分 | Web 前端、iPhone／iPad App 與擴充功能、後端新增程式、原創圖像、建置腳本及專案文件採用 **GNU GPL 第 3 版（GPL-3.0-only）**。整合後的涵蓋程式亦按 GPLv3 分發。 |
| 上游程式及第三方元件 | File Browser／FileBrowser Quantum 原有部分保留 Apache-2.0 授權及署名。其餘程式庫、字型、圖像、系統套件依各自條款使用。個別來源及授權見[第三方說明](THIRD-PARTY.md)及[版權聲明](NOTICE)。 |
| 商標、平台及使用者檔案 | Apple、Finder、macOS、iPhone、iPad 等商標及平台資產歸相應權利人所有。檔案經本服務上傳、儲存或分享，原有版權和授權照樣適用。使用者須自行取得其用途所需的許可，並就其加入、使用或再分發的第三方內容自行承擔責任。 |

如分發涵蓋程式的修改版，須保留適用聲明、標示改動，並依 GPLv3 授予接收者相同權利。分發涵蓋程式的執行檔或 Docker 映像時，須按 GPLv3 第 6 條提供該版本對應的原始碼。本次發行的程式碼、建置設定及下載檔案以同一個版本標籤對應。[v0.8.1 原始碼](https://github.com/makcheunghei/Finder/tree/v0.8.1)

Web Finder 是獨立社群專案，與 Apple 並無隸屬、合作或認可關係。軟件按現狀提供。在適用法律容許的範圍內，作者及貢獻者不提供任何保證，亦不就使用軟件引致的資料遺失或其他損失承擔責任。依法必須承擔的責任仍然適用。[GPLv3 第 15 至 17 條](https://opensource.org/license/gpl-3.0)
