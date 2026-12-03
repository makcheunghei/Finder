import SwiftUI

struct NativeAccountsView: View {
  @Environment(FinderClient.self) private var client
  @Environment(\.dismiss) private var dismiss
  @AppStorage("filesLocationError") private var locationError = ""
  @State private var login: LoginChoice?
  @State private var busy = false
  @State private var error: String?

  private struct LoginChoice: Identifiable {
    let id = UUID()
    var account: NativeAccount?
    var enable = false
  }

  var body: some View {
    NavigationStack {
      Form {
        if let current = client.activeAccount, client.profile != nil {
          Section("使用中的帳戶") {
            NativeAvatarEditor(account: current, client: client, sessionID: client.sessionGeneration)
              .id(client.sessionGeneration)
            LabeledContent("伺服器", value: current.server.absoluteString)
            if let date = client.expiresAt {
              LabeledContent("登入到期", value: date.formatted(date: .abbreviated, time: .standard))
                .accessibilityIdentifier("nativeSessionExpiry")
              if client.renewedUntil == date { Text("已更新登入時段").foregroundStyle(.secondary) }
            }
            if current.credentialID != nil {
              if let kind = NativeBiometrics.kind {
                Button {
                  run { try await client.biometricLogin(current, renewCurrent: true) }
                } label: {
                  Label("驗證並更新 14 日登入", systemImage: kind.symbol)
                }.accessibilityIdentifier("renewBiometric")
              }
              Button("停用" + (NativeBiometrics.kind?.name ?? "生物認證")) {
                run { try await client.disableBiometrics() }
              }
              .accessibilityIdentifier("disableBiometric")
            } else if client.nativeBiometricSupported, let kind = NativeBiometrics.kind {
              Button("啟用 " + kind.name) {
                if client.recentPasswordUntil ?? .distantPast > Date() {
                  run { try await client.enableBiometrics() }
                } else {
                  login = LoginChoice(account: current, enable: true)
                }
              }.accessibilityIdentifier("enableBiometric")
            }
            Button("登出此帳戶", role: .destructive) { run { try await client.logout() } }
              .accessibilityIdentifier("logoutCurrent")
          }
          Section {
            let generation = client.sessionGeneration
            NavigationLink {
              NativeMCPView(client: client, account: current, generation: generation)
                .id(generation)
            } label: {
              Label("MCP 連接", systemImage: "key")
            }
            .accessibilityIdentifier("nativeMCPManagement")
          }
        }
        Section("其他帳戶") {
          ForEach(
            client.accounts.filter { client.profile == nil || $0.id != client.activeAccount?.id }
          ) { account in
            HStack {
              Button {
                guard hasSession(account) else {
                  login = LoginChoice(account: account)
                  return
                }
                run {
                  do {
                    try await client.switchAccount(account)
                    dismiss()
                  } catch let issue as ServiceError where issue.status == 401 {
                    login = LoginChoice(account: account)
                  }
                }
              } label: {
                VStack(alignment: .leading) {
                  Text(account.username)
                  Text(account.server.absoluteString).font(.caption).foregroundStyle(.secondary)
                }
              }.accessibilityIdentifier("switch-" + account.username)
              if hasSession(account) {
                Spacer()
                Menu {
                  Button("登出此帳戶", role: .destructive) { run { try await client.logout(account) } }
                } label: {
                  Image(systemName: "ellipsis.circle")
                }.accessibilityLabel(account.username + " 的帳戶選項")
              }
            }
          }
          Button {
            login = LoginChoice()
          } label: {
            Label("新增帳戶", systemImage: "person.badge.plus")
          }
          .accessibilityIdentifier("addNativeAccount")
        }
        if client.profile != nil {
          if !locationError.isEmpty {
            Section("「檔案」位置") {
              Text(locationError)
              Button("重新連接") { FinderLocation.update(ProviderAccount.current) }
            }
          }
          if let scopes = client.profile?.scopes {
            Section("位置") {
              ForEach(scopes.filter { $0.permissions.view == true }) { scope in
                Label(scope.name, systemImage: "externaldrive")
              }
            }
          }
        }
        if let error { Text(error).foregroundStyle(.red) }
        if busy { ProgressView() }
      }
      .disabled(busy)
      .navigationTitle("帳戶")
      .toolbar { ToolbarItem(placement: .confirmationAction) { Button("完成") { dismiss() } } }
      .sheet(item: $login) { choice in
        LoginScreen(preferred: choice.account, adding: true, offerAgain: choice.enable)
      }
    }
  }

  private func hasSession(_ account: NativeAccount) -> Bool {
    guard let token = RememberedLogins.session(account), let expiry = SessionExpiry.date(in: token)
    else { return false }
    return expiry > Date()
  }

  private func run(_ action: @escaping @MainActor () async throws -> Void) {
    guard !busy else { return }
    busy = true
    error = nil
    Task {
      defer { busy = false }
      do { try await action() } catch { self.error = error.localizedDescription }
    }
  }
}
