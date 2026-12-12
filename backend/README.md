# Finder 後端

Go 1.27，使用 SQLite。由本目錄執行以下指令，首次啟動會以環境變數建立本機測試帳戶 `admin`。Web 及伺服器由同一份原始碼建置。

```sh
(cd ../frontend-finder && npm ci && npm run build)
mkdir -p .qa/state .qa/demo/files .qa/archive/files
export FINDER_BOOTSTRAP_PASSWORD="$(openssl rand -hex 20)"
go run ./cmd/finder -config finder.example.json -web-dist internal/web/dist
```

[本機入口](http://127.0.0.1:8080/finder/) · [部署及舊資料遷移](../DEPLOY.md)

```sh
FINDER_TEST_WEB_DIST="$PWD/internal/web/dist" go test ./...
go vet ./...
CGO_ENABLED=0 go build -trimpath -o .qa/finder ./cmd/finder
```
