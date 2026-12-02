# Finder 0.8.1（Build 15）· iPhone 及 iPad

這個 Universal SwiftUI App 可連接以 FileBrowser Quantum 為基礎的 Finder 伺服器。首次開啟時，請輸入自己的 HTTPS 伺服器網址及帳戶；如伺服器安裝於子路徑，請一併填寫。App 支援記住登入、Files 檔案供應器及「儲存到 Finder」分享擴充功能。檔案瀏覽器、Dock、分頁及文件預覽沿用 Build 15 版面。23 張內置圖示由本專案的向量繪圖程式產生，涵蓋 App、資料夾、檔案類型及裝置。

## 以 Xcode 建置

用 Xcode 開啟 `WebFinder.xcodeproj`，選擇 `WebFinder` scheme。此版本以 Xcode 27.2 驗證，最低支援 iOS／iPadOS 17.0。專案已包含主程式、兩個擴充功能及測試 target。以下指令可在原始碼目錄內建置 simulator 測試：

```sh
xcodebuild -project WebFinder.xcodeproj -scheme WebFinder -configuration Debug \
  -destination 'generic/platform=iOS Simulator' -derivedDataPath build/sim build-for-testing
```

可在 Xcode 選擇 simulator，執行 Product → Test。使用命令列時，將 destination 改為 `id=<simulator ID>`，沿用同一個 DerivedData 目錄並執行 `test-without-building`。後端整合測試從測試環境變數取得隔離測試帳戶。測試使用獨立的範例來源 `Files` 及 `Archive`；資料夾及文件由測試環境提供，請勿指向實際使用者的檔案。隨附的 `project.yml` 可供 XcodeGen 2.46 重新產生專案。

## 設定識別碼與簽署

在同一個 Apple Developer team 註冊三個獨立的 explicit App ID。將專案層級的 `FINDER_BUNDLE_PREFIX` 改成自己控制的反向網域前綴，在三個 target 的 Signing & Capabilities 選擇同一團隊。若使用 XcodeGen，請在 `project.yml` 作相同設定。

| Target | 預設 Bundle ID | 簽署 entitlements |
| --- | --- | --- |
| WebFinder | `org.example.WebFinder` | `Configuration/FinderApp.entitlements`；第一組為共享 session，第二組為主程式專用登入資料 |
| FinderFiles | `org.example.WebFinder.files` | `Configuration/Finder.entitlements`；共享 session |
| FinderShare | `org.example.WebFinder.share` | `Configuration/Finder.entitlements`；共享 session |

兩個測試 target 分別使用主程式 ID 加上 `.Tests` 及 `.UITests`。兩個擴充功能的 ID 均須以主程式 ID 加上句點開頭。保留主程式的 Embed App Extensions 建置階段，以及兩個擴充功能原有的 extension point（`com.apple.fileprovider-nonui` 和 `com.apple.share-services`）。

三個發佈 target 均使用 Keychain Sharing。專案預設以主程式 ID 作為 `FINDER_SHARED_GROUP_SUFFIX`，以主程式 ID 加上 `.saved-login` 作為 `FINDER_LOGIN_GROUP_SUFFIX`。可在專案層級更改這兩個值。三份 provisioning profile 須允許各自所需的群組，並使用相同的 App Identifier Prefix。Xcode 展開 `$(AppIdentifierPrefix)` 時已包含末尾的句點，請以 profile 內的值為準，舊帳戶的前綴可能與 Team ID 不同。擴充功能只需要共享 session 群組；已儲存的密碼及各帳戶的私人 session 留在主程式專用群組。此版本使用 Keychain Sharing，毋須建立 App Groups 容器。

可用 Xcode 自動管理簽署，或為每個 target 選擇對應的 profile。以下示例須換上自己的團隊及前綴，然後在 Organizer 按所需派發方式匯出已簽署版本。

```sh
xcodebuild -project WebFinder.xcodeproj -scheme WebFinder -configuration Release \
  -destination 'generic/platform=iOS' -archivePath build/Finder.xcarchive \
  FINDER_BUNDLE_PREFIX=org.yourcompany DEVELOPMENT_TEAM=YOUR_TEAM_ID archive
```

## 產生未簽署的 arm64 IPA

在乾淨的建置目錄執行以下指令，將實體裝置 Release 產物放進 IPA 的 `Payload` 目錄。

```sh
xcodebuild -project WebFinder.xcodeproj -scheme WebFinder -configuration Release \
  -destination 'generic/platform=iOS' -derivedDataPath build/device ARCHS=arm64 \
  CODE_SIGNING_ALLOWED=NO CODE_SIGNING_REQUIRED=NO CODE_SIGN_IDENTITY= \
  DEPLOYMENT_POSTPROCESSING=YES STRIP_INSTALLED_PRODUCT=YES STRIP_STYLE=all \
  'OTHER_LDFLAGS=$(inherited) -Wl,-no_adhoc_codesign -Wl,-S' build
mkdir -p build/ipa/Payload
cp -R build/device/Build/Products/Release-iphoneos/WebFinder.app build/ipa/Payload/
(cd build/ipa && /usr/bin/zip -X -q -r ../Finder-unsigned.ipa Payload)
```

## 為現有 IPA 重簽

實體裝置需要已簽署的主程式與擴充功能。從原始碼建置可讓 Xcode 自動填入群組前綴。如要直接簽署隨附的 IPA，先解壓縮，將三份 Info.plist 的 `CFBundleIdentifier` 分別改成先前註冊的 ID，再將三份 profile 分別放進所屬 bundle，命名為 `embedded.mobileprovision`。

在三份 Info.plist 內，將 `FinderSharedKeychainGroup` 設為完整的共享群組（包括前綴），`FinderKeychainNamespace` 設為共享群組的 suffix。在主程式 Info.plist 內，另將 `FinderSavedLoginGroup` 設為完整的主程式專用群組。之後更新 App 時，請維持相同的識別碼及群組，讓舊有登入資料可繼續使用。

用 `security cms -D -i embedded.mobileprovision` 檢視各份 profile，依照上表準備三份已展開的簽署 entitlement plist。每份須使用該 target 實際的 `application-identifier`、profile 的 `com.apple.developer.team-identifier` 及獲准的 `keychain-access-groups`。其餘開發／派發 entitlements 應與所選 profile 相符。將 `SIGNING_IDENTITY` 設為與 profile 對應的簽署憑證名稱，先簽兩個擴充功能，再簽主程式。

```sh
app=Payload/WebFinder.app
codesign --force --sign "$SIGNING_IDENTITY" --entitlements FinderFiles.signing.plist "$app/PlugIns/FinderFiles.appex"
codesign --force --sign "$SIGNING_IDENTITY" --entitlements FinderShare.signing.plist "$app/PlugIns/FinderShare.appex"
codesign --force --sign "$SIGNING_IDENTITY" --entitlements WebFinder.signing.plist "$app"
codesign --verify --deep --strict "$app"
zip -X -q -r Finder-signed.ipa Payload
```

## 圖示、授權及鳴謝

原生檔案圖示及 App icon 的繪圖原始碼位於 `Artwork/render.swift`。在 macOS 的本目錄執行 `swift Artwork/render.swift` 即可重新產生 asset catalog 內的 23 張 PNG。不同檔案類型各有圖形及字樣，並保留原有資產名稱供 Dock 及檔案瀏覽器使用。工具列等原生元件在執行時使用系統符號。

本公開版本及專案原創圖稿以 GNU General Public License version 3 only（`GPL-3.0-only`）提供。完整條款及第三方鳴謝見 `LICENSE`、`NOTICE` 及 `THIRD-PARTY.md`。三份文件位於完整 repository 的根目錄，也隨獨立原始碼套件附上。伺服器整合建基於 FileBrowser Quantum 及其貢獻者的工作。SwiftUI、UIKit、File Provider 及 PDFKit 由 Apple 作業系統提供。[FileBrowser Quantum](https://github.com/gtsteffaniak/filebrowser)
