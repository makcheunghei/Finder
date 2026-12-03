# 部署 Web Finder

準備一部已安裝 Docker 及 Docker Compose 的主機。下載並解壓部署包，然後在包含 `deploy/` 的目錄執行以下指令。[下載部署包](https://github.com/makcheunghei/Finder/releases/download/v0.9.0/Finder-0.9.0-deploy.zip)

## 啟動服務

指令會取得適合目前 Docker 主機的映像，並以隨附的 Compose 設定啟動服務。

```sh
release=https://github.com/makcheunghei/Finder/releases/download/v0.9.0
image="web-finder-0.9.0-linux-$(docker version --format '{{.Server.Arch}}').tar.gz"
curl -fLO "$release/$image"
docker image load --input "$image"
cd deploy/self-hosted
docker compose up -d --wait
```

如已下載映像，可以直接用 `docker image load --input` 載入該檔案，再執行上面的 Compose 指令。[下載檔案的 SHA-256](https://github.com/makcheunghei/Finder/releases/download/v0.9.0/SHA256SUMS)

## 首次登入

在 Docker 主機開啟 [http://127.0.0.1:8080/](http://127.0.0.1:8080/)。首次啟動空白資料卷時，服務會產生專用臨時密碼。在剛才的 `deploy/self-hosted` 目錄執行下列指令，使用帳戶 `admin` 登入，再按畫面設定新密碼。

```sh
docker compose logs --no-color finder | grep -F 'Generated initial admin password'
```

登入後，在「Files」建立資料夾，上傳一個檔案即可開始使用。iPhone 及 iPad App 的「伺服器」欄填入裝置可存取的 HTTPS 網址，使用同一個 Finder 帳戶登入。

## 儲存位置

預設設定會建立兩個 Docker 命名卷。重新建立容器時，只要沿用相同 Compose 專案及卷，帳戶、檔案和回收筒記錄便會保留。[Compose 設定](deploy/self-hosted/compose.yaml) · [Finder 設定](deploy/self-hosted/finder.yaml)

| 容器內位置 | 用途 |
| --- | --- |
| `/state` | 帳戶、設定、分享、檔案工作及回收記錄 |
| `/storage/files` | 在網頁及 App 的「Files」內可見的檔案 |
| `/storage/trash` | 該來源的回收筒 |
| `/config/finder.yaml` | 服務設定 |

如使用自己的 NAS 目錄，可將 Compose 的 `storage:/storage` 改為 bind mount。服務使用 UID 1000、GID 1000。該帳戶需要檔案目錄的讀寫權限。回收目錄須由該帳戶擁有、權限設為 `0700`，並與檔案目錄位於同一檔案系統。管理員可在右上角帳戶選單的設定頁管理各帳戶可見的來源。

## 更新及備份

更新前在 `deploy/self-hosted` 執行 `docker compose stop finder`，備份 `state`、`storage` 及 `finder.yaml`。載入新版映像並更新 Compose 的映像標籤後，執行 `docker compose up -d --wait`。`docker compose down -v` 會一併刪除命名卷。

如 8080 已被使用，可在 `deploy/self-hosted/.env` 加入 `FINDER_PORT=18080` 後重新啟動。檢查服務狀態可用 `docker compose ps` 及 `docker compose logs --tail=80 finder`。

## MCP 連接

已配置 HTTPS 網址嘅 Finder 可另行啟用 MCP，使用 Finder OAuth 或個人 Token 連接。Docker 預設設定維持 MCP 停用。[設定 Finder MCP](docs/mcp/SETUP.md)

## 從原始碼建置

從 Git 專案根目錄執行以下指令，即可用同一套 Compose 設定啟動本機建置的映像。

```sh
docker build --build-arg FINDER_VERSION=0.9.0 --build-arg FINDER_REVISION="$(git rev-parse HEAD)" -t web-finder:0.9.0 .
cd deploy/self-hosted
docker compose up -d --wait
```

[發行檔案](https://github.com/makcheunghei/Finder/releases/tag/v0.9.0) · [第三方元件及版權](THIRD-PARTY.md)
