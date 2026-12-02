# 部署 Finder 0.8.1（Build 15）

準備一部能執行 Linux 容器的 Docker 主機，並安裝支援 `docker compose up --wait` 的 Compose。以下指令由解壓後的部署包根目錄，或已切換至 v0.8.1 的原始碼目錄開始。Docker Engine 可以是本機 Linux，亦可以是使用 Linux 容器的 Docker Desktop。

## 1. 核對檔案並載入映像

在同一個下載目錄放好 `SHA256SUMS`、`Finder-0.8.1-deploy.zip` 及所需架構的映像，再核對你實際下載的檔案。以下以 amd64 為例，ARM 主機將 `amd64` 改為 `arm64`。macOS 可用 `shasum -a 256 -c -` 取代最後的 `sha256sum -c -`。每個下載的檔案均應顯示 `OK`。[發行下載](https://github.com/makcheunghei/Finder/releases/tag/v0.8.1)

```sh
awk '$2 == "Finder-0.8.1-deploy.zip" || $2 == "web-finder-0.8.1-linux-amd64.tar.gz"' SHA256SUMS | sha256sum -c -
unzip Finder-0.8.1-deploy.zip
```

在下載目錄載入映像。

```sh
arch="$(docker version --format '{{.Server.Arch}}')"
docker image load --input "web-finder-0.8.1-linux-${arch}.tar.gz"
docker image inspect web-finder:0.8.1 --format '{{.Os}}/{{.Architecture}}'
```

Intel／AMD 主機應顯示 `linux/amd64`，ARM 主機應顯示 `linux/arm64`。兩個映像使用同一個本機標籤，按 Docker 伺服器架構載入其中一個。映像內已有後端、網頁、圖示及 PDF 預覽資產。[Docker 映像載入說明](https://docs.docker.com/reference/cli/docker/image/load/)

## 2. 啟動並登入

使用部署包時，從下載目錄執行以下指令。使用原始碼時，從 Git 專案根目錄直接進入 `deploy/self-hosted`。

```sh
cd Finder-0.8.1-deploy/deploy/self-hosted
docker compose up -d --wait
docker compose ps
curl --fail --silent --show-error http://127.0.0.1:8080/health
docker compose logs --no-color finder | grep -F 'Generated initial admin password'
```

在 Docker 主機開啟 **http://127.0.0.1:8080/**。首次使用空白狀態卷時，以 `admin` 及最後一行日誌中的臨時密碼登入，跟畫面設定自己的新密碼。該密碼只在這次初始化時產生。請將新密碼保存在自己的密碼管理器。已完成初始化的安裝直接使用原有帳戶。

如果主機的 8080 已被佔用，可在 `deploy/self-hosted/.env` 設定一行 `FINDER_PORT=18080`，重新執行 `docker compose up -d --wait`，並在網址及反向代理上游使用 18080。首次驗收可在「Files」建立測試資料夾、上傳一份文字檔、移到回收筒再還原。

## 3. 設定檔案儲存

預設 Compose 建立兩個由 Docker 管理的卷，重新建立容器會沿用資料。服務以 UID 1000、GID 1000 運行。[Compose 設定](deploy/self-hosted/compose.yaml) · [Finder 設定](deploy/self-hosted/finder.yaml) · [Docker 卷](https://docs.docker.com/engine/storage/volumes/)

| 掛載位置 | 用途 |
| --- | --- |
| `/state` | SQLite 帳戶、設定、分享、檔案工作、回收記錄及快取 |
| `/storage/files` | 網頁和 App 內「Files」的檔案 |
| `/storage/trash` | 該來源的回收筒內容，與原檔放在同一個卷 |
| `/config/finder.yaml` | 唯讀的服務設定 |

要使用 NAS 或現有檔案，可在 Compose 將 `storage:/storage` 換成一個 bind mount。下例使用空白的 `/srv/finder/storage`。在 Linux 主機建立兩個子目錄，讓服務帳戶可以讀寫。**回收目錄必須由服務帳戶擁有並設為 0700**，否則 Finder 會將回收筒視為無法使用。掛入現有資料時，按實際來源設定 ACL，避免遞迴改動整個磁碟的擁有者。

```sh
sudo install -d -o 1000 -g 1000 -m 0750 /srv/finder/storage /srv/finder/storage/files
sudo install -d -o 1000 -g 1000 -m 0700 /srv/finder/storage/trash
```

```yaml
      - type: bind
        source: /srv/finder/storage
        target: /storage
        bind:
          create_host_path: false
```

如要加入第二個儲存位置，另掛一個卷，並在 `finder.yaml` 的 `server.sources` 加入獨立名稱、檔案路徑及該來源的 `trashPath`。檔案與回收路徑應位於同一檔案系統的不同目錄。重新建立容器後，在右上角帳戶選單的管理設定選擇哪些帳戶可以看見新來源。

## 4. 讓 iPhone、iPad 及其他電腦連入

Compose 預設把服務綁定到 Docker 主機的 loopback。手機上的 `127.0.0.1` 指向手機本身。要讓其他裝置連線，請準備它們可解析的域名及信任的 HTTPS 憑證。以下範例使用與 Docker 同一部主機上運行的 Caddy。

1. 將自己的域名指向 Caddy。把範例內的 `finder.example.com` 換成該域名，將站點加入主機的 Caddy 設定，驗證後重新載入。範例的上游為 `127.0.0.1:8080`。如 Caddy 在另一個容器，請將兩個服務放在同一個 Docker 網絡，以上游服務名稱及容器埠 `finder:8080` 連接。[Caddy 範例](deploy/self-hosted/Caddyfile.example) · [Caddy 反向代理](https://caddyserver.com/docs/quick-starts/reverse-proxy)
2. 在 `finder.yaml` 的 `http` 加入 `externalUrl: https://finder.example.com`，改用自己的網址。當所有外部請求經這個代理進入時，加入 `trustProxyHeaders: true` 及 `trustedProxies`，後者填寫 Finder 實際收到連線的代理 IP（IPv4 可用該位址加 `/32`）。同機主機代理經 Docker 發佈埠時，可用下列指令查看該網絡的 gateway；容器代理則使用代理在共用網絡的位址。

   ```sh
   docker inspect "$(docker compose ps -q finder)" --format '{{range .NetworkSettings.Networks}}{{println .Gateway}}{{end}}'
   docker compose restart finder
   ```

3. 先從另一部裝置的瀏覽器開啟自己的 HTTPS 網址，登入並打開「Files」。再在已簽署安裝的 Finder App，於「伺服器」填入**同一個 HTTPS 網址**，以同一個帳戶登入。可從一部裝置搬移測試檔，再在另一部裝置打開目的地核對。支援的裝置可在首次登入後啟用生物認證。

## 5. 建置或安裝原生 App

原始碼 ZIP 提供通用 iPhone／iPad Xcode 專案、Swift 原始碼、圖像及兩個擴充功能。解壓後以 Xcode 開啟 `WebFinder.xcodeproj`，選取 `WebFinder` scheme。內附 README 說明如何選擇自己的 Bundle ID 和開發團隊，以及為主程式、File Provider、Share Extension 配置不同的 App ID 和共用 Keychain 權限。

提供的 IPA 是 **arm64 裝置用 Release**。要在實體 iPhone 或 iPad 安裝，請按原始碼內的步驟用自己的憑證和 provisioning profile 簽署，或直接用 Xcode 選擇已登記裝置並執行。測試模擬器時，使用原始碼建立模擬器版本。[Apple 裝置部署說明](https://developer.apple.com/documentation/xcode/distributing-apps-to-your-development-devices)

## 6. 更新與保留資料

在 `deploy/self-hosted` 用 `docker compose stop finder` 停止寫入，然後按平時的備份方法保存 `state`、`storage` 及 `finder.yaml`。一併保存 SQLite 所在的整個狀態卷和每個來源的回收目錄，讓工作與回收記錄可與檔案對應。

載入新版本的映像，修改 Compose 的映像標籤，保持相同的 Compose 專案名稱及卷，執行 `docker compose up -d --wait`。然後以原有帳戶登入，核對原檔及回收筒。如要回復較舊版本，使用該版本的映像與更新前同一時間點的卷備份。`docker compose down -v` 會刪除這套部署的命名卷。

| 狀況 | 可檢查的位置 |
| --- | --- |
| 找不到映像或出現 `exec format error` | 比對 Docker 伺服器架構及 `docker image inspect` 結果，重新載入相應的壓縮檔。 |
| 容器健康檢查失敗或出現 `permission denied` | 用 `docker compose logs --tail=80 finder` 查看錯誤，檢查設定檔對 UID 1000 可讀，資料庫、檔案及回收路徑對該 UID 可寫。 |
| 可以上傳檔案，移到回收筒卻回傳 503 | 檢查 `trashPath` 指向已存在、權限為 0700 的私有目錄，並與檔案來源同屬一個檔案系統。 |
| 網頁可登入，但手機連不上 | 在手機瀏覽器測同一個 HTTPS 網址，再檢查域名解析、憑證鏈及 App 填寫的位址。 |
| 簽署後只有主 App 能登入，系統「檔案」或分享擴充讀不到帳戶 | 核對三個 target 的團隊、App ID prefix 與共用 Keychain access group，並重新安裝簽署一致的整套 App。 |

## 原始碼與版權

發行頁同時提供 iPhone／iPad 原始碼、未簽署 IPA 及對應的專案原始碼。專案採用 GPL-3.0-only，第三方權利和使用者內容的責任見[版權聲明](NOTICE)及[第三方說明](THIRD-PARTY.md)。[v0.8.1 原始碼](https://github.com/makcheunghei/Finder/tree/v0.8.1)
