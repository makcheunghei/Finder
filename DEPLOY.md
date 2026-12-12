# 部署 Web Finder 0.10.0 · Build 23

以下步驟適用於已安裝 Docker、Docker Compose v2、Bash、curl 及 unzip 的 Linux 主機。預設只開放主機的 `127.0.0.1:8080`。準備在其他裝置登入時，請一併設定 HTTPS。

**已有 0.9.0 的帳戶或檔案？** 請先看[離線遷移指南](docs/MIGRATION.md)。新版使用 `finder.json` 及新的 SQLite 結構，直接換映像或把 `finder.yaml` 改名都無法完成升級。

## 1. 下載和核對

在空目錄用 Bash 執行。按 Docker 伺服器的架構選擇 `amd64` 或 `arm64`，如已手動下載[發行檔案](https://github.com/makcheunghei/Finder/releases/tag/v0.10.0)，可略過相應的下載指令。

```bash
release=https://github.com/makcheunghei/Finder/releases/download/v0.10.0
image="web-finder-0.10.0-linux-$(docker version --format '{{.Server.Arch}}').tar.gz"
bundle=Finder-0.10.0-deploy.zip
curl -fLO "$release/$bundle" &&
curl -fLO "$release/$image" &&
curl -fLO "$release/SHA256SUMS" &&
sha256sum --check --ignore-missing SHA256SUMS
```

確認部署包和映像都顯示 `OK` 才繼續。預設服務名稱是 `finder`，Compose 使用已載入的 `web-finder:0.10.0`。要指定另一個本機標籤，可設定 `FINDER_IMAGE`。

```bash
docker image load --input "$image" &&
docker image inspect web-finder:0.10.0 --format '{{.Os}}/{{.Architecture}}' &&
unzip "$bundle" &&
cd deploy/self-hosted &&
cp finder.json.example finder.json
```

## 2. 準備資料目錄

[Compose](deploy/self-hosted/compose.yaml) 掛載一份唯讀設定檔、一個可寫狀態目錄及兩個檔案來源的父目錄。請先建立所有掛載路徑。以下例子只適用於全新安裝，使用三個空目錄。在現有 NAS 上請先核對路徑、擁有者及權限，避免改動現有資料。

```bash
cat > .env <<'EOF'
FINDER_STATE_DIR=/srv/finder/state
FINDER_FASTDATA_DIR=/srv/finder/volume1
FINDER_NEWDATA_DIR=/srv/finder/volume2
EOF
source ./.env
sudo install -d -o 1000 -g 1000 -m 0700 "$FINDER_STATE_DIR"
sudo install -d -o 1000 -g 1000 -m 0750 \
  "$FINDER_FASTDATA_DIR" "$FINDER_FASTDATA_DIR/files" \
  "$FINDER_NEWDATA_DIR" "$FINDER_NEWDATA_DIR/files"
```

| 主機設定 | 容器內位置 | 用途 |
| --- | --- | --- |
| `FINDER_CONFIG_FILE`，預設 `./finder.json` | `/config/finder.json` | 唯讀 JSON 設定 |
| `FINDER_STATE_DIR` | `/state` | `finder.sqlite` 保存帳戶、權限、分享、工作、回收記錄及 MCP 授權 |
| `FINDER_FASTDATA_DIR` | `/storage/fastdata` | 第一個來源的父目錄 |
| `FINDER_NEWDATA_DIR` | `/storage/newdata` | 第二個來源的父目錄 |

服務以 UID/GID `1000:1000` 執行。每個可寫來源的 `files` 存放使用者檔案，`trash`、`stage` 及 `park` 供回收及檔案操作使用。四個目錄須在同一檔案系統內，請整個父目錄一起掛載。服務可在可寫父目錄建立後三個目錄，已有的目錄須由 UID 1000 擁有，權限為 `0700`。

## 3. 設定網址和管理員

編輯剛才複製的 [JSON 範本](deploy/self-hosted/finder.json.example)。`sources` 內的 `files` 和 `trash` 要填容器內路徑，來源名稱 `name` 須唯一。

- **本機試用**　設 `"baseURL": "/"`、`"publicURL": ""` 及 `"enabled": false`（在 `mcp` 內）。如主機埠已被佔用，可在 `.env` 加入 `FINDER_PORT=18080`。
- **HTTPS**　把 `publicURL` 改為實際對外網址，例如 `https://finder.example.com/`。讓同一主機的反向代理將請求轉到 `127.0.0.1:8080`，保留主機名稱及路徑。若使用 `https://finder.example.com/finder/`，`baseURL` 也要設為 `/finder/`。只將 Finder 實際收到的可信代理 IP 或網段列入 `trustedProxies`。

首次初始化空資料庫時，請自行提供 `admin` 密碼，長度上限為 72 個 UTF-8 位元組。`bootstrapAdmin.passwordEnv` 填的是環境變數名稱。以下指令會隱藏輸入，密碼毋須寫入設定檔或從日誌取得。

```bash
IFS= read -r -s -p 'Finder admin password: ' FINDER_BOOTSTRAP_PASSWORD
printf '\n'
export FINDER_BOOTSTRAP_PASSWORD
docker compose config --quiet &&
docker compose up -d --wait
unset FINDER_BOOTSTRAP_PASSWORD
```

`unset` 只清除目前 shell 的變數。確認首次啟動成功後，可用以下指令在沒有初始密碼的環境下重建容器。已有帳戶時，這個變數不會重設密碼。

```bash
docker compose up -d --force-recreate --wait finder &&
docker compose exec -T finder /finder -healthcheck http://127.0.0.1:8080/health
```

## 4. 驗證登入和操作

在 Docker 主機開啟 [Finder](http://127.0.0.1:8080/)，如已設定 `publicURL`，請直接開啟該網址。用 `admin` 及剛才設定的密碼登入。選擇可寫來源，上傳一個測試檔，建立 ZIP，預覽清單後解壓縮到新資料夾，核對檔案內容。iPhone 或 iPad 的「伺服器」欄請填裝置能連接的 HTTPS 網址。

如啟動失敗，執行 `docker compose ps` 和 `docker compose logs --tail=80 finder`。先核對 JSON 欄位、掛載路徑、目錄權限，以及空資料庫所需的初始密碼。修改唯讀掛載的設定檔後，用 `docker compose up -d --force-recreate --wait finder` 重新載入。

MCP 預設停用。有 HTTPS 網址後，可按[設定指南](docs/mcp/SETUP.md)啟用 Finder OAuth 及個人 Token。

## 備份與原始碼建置

備份前先停止其他寫入程序，在 `deploy/self-hosted` 執行 `docker compose stop finder`。一起保存 `.env`、`finder.json`、Compose 定義、整個狀態目錄及兩個來源父目錄，記錄映像版本。確認備份完成後用 `docker compose up -d --wait` 恢復服務。

從 [0.10.0 完整原始碼](docs/SOURCE.md)建置時，在專案根目錄執行 `docker build -t web-finder:0.10.0 .`，然後進入 `deploy/self-hosted`，複製設定範本，按上述步驟準備目錄及啟動服務。
