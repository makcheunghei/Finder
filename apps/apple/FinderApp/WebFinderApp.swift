import SwiftUI

@main struct WebFinderApp: App {
  @UIApplicationDelegateAdaptor(PadMenuDelegate.self) private var menuDelegate
  @State private var sessions = NativeSessionHost()
  private var client: FinderClient { sessions.current }
  @State private var enrollmentError: String?
  @State private var ready = false
  var body: some Scene {
    WindowGroup {
      ZStack {
        if !ready {
          ProgressView()
        } else if let user = client.profile {
          NativeFinderHome(user: user).id(client.sessionGeneration)
            .alert(
              "使用 " + (NativeBiometrics.kind?.name ?? "生物認證") + " 登入 Finder？",
              isPresented: Binding(
                get: { client.enrollmentOffer }, set: { client.enrollmentOffer = $0 })
            ) {
              Button("啟用") {
                let selected = client
                selected.acknowledgeOffer()
                Task {
                  do { try await selected.enableBiometrics() } catch {
                    if selected === client { enrollmentError = error.localizedDescription }
                  }
                }
              }
              Button("暫時不用", role: .cancel) { client.acknowledgeOffer() }
            } message: {
              Text(
                "日後可驗證身分，重新登入 " + user.username + "（" + (client.base?.absoluteString ?? "") + "）。")
            }
        } else if let issue = client.connectionIssue {
          ContentUnavailableView {
            Label("無法連接伺服器", systemImage: "wifi.exclamationmark")
          } description: {
            Text(issue)
          } actions: {
            Button("重試") { Task { await client.resume() } }
            Button("切換帳戶") { client.showLoginPicker() }
          }
        } else {
          LoginScreen()
        }
      }
      .environment(client)
      .preferredColorScheme(.dark)
      .alert(
        "未能啟用生物認證",
        isPresented: Binding(
          get: { enrollmentError != nil }, set: { if !$0 { enrollmentError = nil } })
      ) {
        Button("好", role: .cancel) {}
      } message: {
        Text(enrollmentError ?? "")
      }
      .modifier(NativeSessionMonitor(sessions: sessions, ready: ready))
      .task {
        guard !ready else { return }
        await client.resume()
        ready = true
      }
    }
  }
}

struct LoginScreen: View {
  @Environment(FinderClient.self) private var client
  @Environment(\.dismiss) private var dismiss
  var preferred: NativeAccount? = nil
  var adding = false
  var offerAgain = false
  @State private var choosingAccount = false
  @State private var server =
    UserDefaults.standard.string(forKey: "server") ?? ""
  @State private var username = ""
  @State private var password = ""
  @State private var otp = ""
  @State private var remember = false
  @State private var rememberRequested = false
  @State private var initialized = false
  @State private var needsNewPassword = false
  @State private var replacement = ""
  @State private var error = ""
  @State private var busy = false
  private func loadCredentials(preferredUser: String? = nil) {
    password = ""
    otp = ""
    replacement = ""
    needsNewPassword = false
    remember = false
    error = ""
    username = preferredUser ?? ""
    guard let url = try? FinderClient.serverURL(server) else { return }
    let saved =
      preferredUser.flatMap { RememberedLogins.lookup(server: url, username: $0) }
      ?? (preferredUser == nil ? RememberedLogins.mostRecent(on: url) : nil)
    if let saved {
      username = saved.username
      password = saved.password
      remember = true
    }
  }

  private var serverInput: Binding<String> {
    Binding(
      get: { server },
      set: { value in
        let previous = try? FinderClient.serverURL(server)
        server = value
        if previous != (try? FinderClient.serverURL(value)) {
          rememberRequested = false
          loadCredentials()
        }
      })
  }

  private var userInput: Binding<String> {
    Binding(
      get: { username },
      set: { value in
        if username != value {
          loadCredentials(preferredUser: value)
          if rememberRequested { remember = true }
        }
      })
  }

  private var rememberInput: Binding<Bool> {
    Binding(
      get: { remember },
      set: { value in
        if !value, let url = try? FinderClient.serverURL(server), !username.isEmpty {
          do { try RememberedLogins.forget(server: url, username: username) } catch {
            self.error = error.localizedDescription
            return
          }
        }
        rememberRequested = value
        remember = value
      })
  }

  var body: some View {
    NavigationStack {
      Form {
        if !adding && !client.accounts.isEmpty {
          Section {
            Button("選擇帳戶") { choosingAccount = true }.accessibilityIdentifier("loginAccounts")
          }
        }
        Section("伺服器") {
          TextField("https://finder.example", text: serverInput).textContentType(.URL).keyboardType(
            .URL
          )
          .textInputAutocapitalization(.never).autocorrectionDisabled().accessibilityIdentifier(
            "loginServer"
          ).disabled(preferred != nil)
        }
        Section {
          TextField("用戶名稱", text: userInput).textContentType(.username).textInputAutocapitalization(
            .never
          ).autocorrectionDisabled().accessibilityIdentifier("loginUsername").disabled(
            preferred != nil)
          SecureField("密碼", text: $password).textContentType(.password).accessibilityIdentifier(
            "loginPassword")
          if needsNewPassword {
            SecureField("新密碼", text: $replacement).textContentType(.newPassword)
          }
          TextField("一次性驗證碼（如適用）", text: $otp).textContentType(.oneTimeCode).keyboardType(
            .numberPad)
          Button {
            rememberInput.wrappedValue.toggle()
          } label: {
            HStack(spacing: 10) {
              Image(systemName: remember ? "checkmark.square.fill" : "square")
                .foregroundStyle(remember ? Color.accentColor : .secondary)
              Text("記住帳號及密碼")
              Spacer()
            }.contentShape(Rectangle())
          }
          .buttonStyle(.plain)
          .accessibilityRepresentation { Toggle("記住帳號及密碼", isOn: rememberInput) }
          .accessibilityIdentifier("rememberLogin")
        } header: {
          Text("登入資料")
        } footer: {
          Text("每次登入有效 14 日。")
        }
        if !offerAgain, let url = try? FinderClient.serverURL(server),
          let saved = client.accounts.first(where: {
            $0.server == url && $0.username == username && $0.credentialID != nil
          }),
          let kind = NativeBiometrics.kind
        {
          Button {
            busy = true
            error = ""
            Task {
              defer { busy = false }
              do { try await client.biometricLogin(saved) } catch {
                self.error = error.localizedDescription + " 你可以使用密碼登入。"
              }
            }
          } label: {
            Label("使用 " + kind.name + " 登入", systemImage: kind.symbol)
          }
          .accessibilityIdentifier("biometricLogin")
        }
        if error.isEmpty, let notice = client.signInNotice {
          Text(notice).foregroundStyle(.secondary)
        }
        if !error.isEmpty { Text(error).foregroundStyle(.red) }
        Button {
          busy = true
          error = ""
          Task {
            defer { busy = false }
            do {
              try await client.login(
                address: server, user: username, password: password, otp: otp,
                newPassword: needsNewPassword ? replacement : nil, remember: remember,
                offerAgain: offerAgain)
              replacement = ""
              password = ""
              otp = ""
            } catch let reason as ServiceError
              where reason.message.lowercased().contains("password change")
            {
              needsNewPassword = true
              self.error = "請設定新密碼再登入。"
            } catch { self.error = error.localizedDescription }
          }
        } label: {
          if busy { ProgressView() } else { Text("登入 Finder") }
        }
        .disabled(
          busy || server.isEmpty || username.isEmpty || password.isEmpty
            || (needsNewPassword && replacement.isEmpty))
      }.disabled(busy).navigationTitle(adding ? "登入帳戶" : "Finder")
        .toolbar {
          if adding {
            ToolbarItem(placement: .cancellationAction) {
              Button("取消") { dismiss() }.disabled(busy)
            }
          }
        }
        .interactiveDismissDisabled(busy)
        .sheet(isPresented: $choosingAccount) { NativeAccountsView() }
        .onAppear {
          guard !initialized else { return }
          initialized = true
          let provided =
            UserDefaults.standard.volatileDomain(forName: UserDefaults.argumentDomain)["account"]
            as? String
          if let preferred {
            server = preferred.server.absoluteString
            loadCredentials(preferredUser: preferred.username)
          } else if adding {
            loadCredentials(preferredUser: "")
          } else {
            let last = client.accounts.first {
              $0.server == (try? FinderClient.serverURL(server)) && $0.credentialID != nil
            }
            loadCredentials(preferredUser: provided?.isEmpty == false ? provided : last?.username)
          }
        }
    }
  }
}
