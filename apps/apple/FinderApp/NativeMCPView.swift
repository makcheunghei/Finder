import SwiftUI
import UIKit
import UniformTypeIdentifiers

enum NativeMCPRequest {
  static func headers(for account: NativeAccount) throws -> [String: String] {
    guard var origin = URLComponents(url: account.server, resolvingAgainstBaseURL: false),
      let scheme = origin.scheme?.lowercased(), ["https", "http"].contains(scheme),
      let host = origin.host, !host.isEmpty,
      origin.user == nil, origin.password == nil, origin.query == nil, origin.fragment == nil,
      let username = account.username.addingPercentEncoding(
        withAllowedCharacters: CharacterSet(
          charactersIn: "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-._~"))
    else { throw URLError(.badURL) }
    origin.scheme = scheme
    origin.percentEncodedPath = ""
    guard let value = origin.string else { throw URLError(.badURL) }
    return ["Origin": value, "X-Finder-Username": username]
  }
}

private enum MCPManagementKind: String, CaseIterable {
  case tokens
  case grants = "oauth-grants"

  var title: String { self == .tokens ? "個人 Token" : "OAuth 授權" }
}

private enum MCPScope: String, CaseIterable, Identifiable {
  case read, create, modify, delete, download, share, revoke, purge, admin

  static let optional: [Self] = [.download, .share, .revoke, .purge, .admin]
  var id: Self { self }
  var wireValue: String { "finder:" + rawValue }
  var title: String {
    switch self {
    case .read: "讀取"
    case .create: "新增"
    case .modify: "修改"
    case .delete: "移入回收筒及搬移"
    case .download: "簽發下載連結"
    case .share: "建立及管理分享"
    case .revoke: "撤銷檔案分享"
    case .purge: "永久清理"
    case .admin: "管理操作"
    }
  }

  static func title(for scope: String) -> String {
    allCases.first { $0.wireValue == scope }?.title ?? scope
  }
}

private struct MCPCredential: Decodable, Identifiable {
  let id: String
  let name: String
  let clientID: String?
  let scopes: [String]
  let expiresAt: String

  enum CodingKeys: String, CodingKey {
    case id, name, scopes
    case clientID = "client_id"
    case expiresAt = "expires_at"
  }

  var expiry: String {
    let instant =
      (try? Date.ISO8601FormatStyle(includingFractionalSeconds: true).parse(expiresAt))
      ?? (try? Date.ISO8601FormatStyle().parse(expiresAt))
    return instant?.formatted(date: .abbreviated, time: .shortened) ?? expiresAt
  }
}

private struct MCPCredentialList: Decodable {
  let tokens: [MCPCredential]?
  let grants: [MCPCredential]?
}

private struct MCPTokenIssue: Decodable {
  let token: String
  let credential: MCPCredential
}

struct NativeMCPView: View {
  let client: FinderClient
  let account: NativeAccount
  let generation: UUID
  @State private var kind = MCPManagementKind.tokens
  @State private var credentials: [MCPManagementKind: [MCPCredential]] = [:]
  @State private var currentLoad: [MCPManagementKind: UUID] = [:]
  @State private var error: String?
  @State private var createToken = false
  @State private var revokeCandidate: MCPCredential?
  @State private var confirmRevoke = false
  @State private var revoking = false

  var body: some View {
    Group {
      if client.isMCPSession(account, generation: generation) {
        management
      } else {
        ContentUnavailableView(
          "請重新開啟 MCP 連接", systemImage: "person.crop.circle.badge.exclamationmark")
      }
    }
    .navigationTitle("MCP 連接")
  }

  private var management: some View {
    Form {
      Section {
        LabeledContent("帳戶", value: account.username)
          .accessibilityIdentifier("nativeMCPExpectedAccount")
        Picker("連接方式", selection: $kind) {
          ForEach(MCPManagementKind.allCases, id: \.self) {
            Text($0.title).tag($0)
          }
        }
        .pickerStyle(.segmented)
        .disabled(revoking)
      }
      Section {
        if let error {
          Text(error).foregroundStyle(.secondary)
          Button("重試") { Task { await reload(kind) } }
        } else if let entries = credentials[kind] {
          if kind == .tokens {
            Button("建立個人 Token", systemImage: "plus") { createToken = true }
              .accessibilityIdentifier("nativeMCPCreateToken")
          }
          if entries.isEmpty {
            Text(kind == .tokens ? "未有個人 Token" : "未有 OAuth 授權")
              .foregroundStyle(.secondary)
          }
          ForEach(entries) { credential in
            VStack(alignment: .leading, spacing: 5) {
              Text(credential.name).font(.headline)
              if let clientID = credential.clientID {
                Text(clientID).font(.caption).foregroundStyle(.secondary)
                  .textSelection(.enabled)
              }
              Text(credential.scopes.map(MCPScope.title(for:)).joined(separator: "、"))
                .font(.subheadline).foregroundStyle(.secondary)
              Text("到期：\(credential.expiry)").font(.caption).foregroundStyle(.secondary)
              Button("撤銷", role: .destructive) {
                revokeCandidate = credential
                confirmRevoke = true
              }
              .buttonStyle(.borderless)
              .accessibilityLabel("撤銷 " + credential.name)
            }
          }
        } else {
          ProgressView()
        }
      } footer: {
        if kind == .grants {
          Text("由 MCP 客戶端發起連接，再到 Finder 網頁確認 OAuth 授權。")
        }
      }
      .disabled(revoking)
    }
    .task(id: kind) { await reload(kind) }
    .refreshable { await reload(kind) }
    .sheet(isPresented: $createToken, onDismiss: { Task { await reload(.tokens) } }) {
      NativeMCPTokenForm(
        username: account.username, allowsAdmin: client.profile?.permissions?.admin == true,
        issue: issueToken)
    }
    .alert("撤銷授權？", isPresented: $confirmRevoke, presenting: revokeCandidate) { credential in
      Button("撤銷", role: .destructive) {
        let selectedKind = kind
        revoking = true
        Task { await revoke(credential, kind: selectedKind) }
      }
      Button("取消", role: .cancel) {}
    } message: { credential in
      Text("「\(credential.name)」將無法再連接 Finder MCP。")
    }
  }

  private func reload(_ requested: MCPManagementKind) async {
    let load = UUID()
    currentLoad[requested] = load
    if kind == requested { error = nil }
    do {
      let data = try await client.sendMCP(
        requested.rawValue, account: account, generation: generation)
      let result = try JSONDecoder().decode(MCPCredentialList.self, from: data)
      guard let entries = requested == .tokens ? result.tokens : result.grants else {
        throw URLError(.cannotParseResponse)
      }
      guard currentLoad[requested] == load else { return }
      credentials[requested] = entries
    } catch is CancellationError {
      return
    } catch {
      guard !Task.isCancelled, currentLoad[requested] == load, kind == requested else { return }
      self.error =
        (error as? ServiceError)?.status == 404
        ? "這部伺服器未提供 MCP 授權管理。"
        : "無法載入\(requested.title)。\(error.localizedDescription)"
    }
  }

  private func issueToken(_ input: [String: Any]) async throws -> MCPTokenIssue {
    let data = try await client.sendMCP(
      MCPManagementKind.tokens.rawValue, account: account, generation: generation,
      method: "POST", json: input)
    return try JSONDecoder().decode(MCPTokenIssue.self, from: data)
  }

  private func revoke(_ credential: MCPCredential, kind: MCPManagementKind) async {
    defer { revoking = false }
    guard !credential.id.isEmpty, !credential.id.contains("/") else { return }
    do {
      _ = try await client.sendMCP(
        kind.rawValue + "/" + credential.id, account: account, generation: generation,
        method: "DELETE")
    } catch let error as ServiceError where error.status == 404 {
      // Another Finder client may already have revoked it.
    } catch is CancellationError {
      return
    } catch {
      self.error = "無法撤銷授權。\(error.localizedDescription)"
      return
    }
    await reload(kind)
  }
}

private struct NativeMCPTokenForm: View {
  private enum Preset: String {
    case read, inherit
  }

  let username: String
  let allowsAdmin: Bool
  let issue: @MainActor ([String: Any]) async throws -> MCPTokenIssue
  @Environment(\.dismiss) private var dismiss
  @Environment(\.scenePhase) private var scenePhase
  @FocusState private var editingName: Bool
  @State private var name = ""
  @State private var preset = Preset.read
  @State private var days = 14
  @State private var scopes: Set<MCPScope> = []
  @State private var issued: MCPTokenIssue?
  @State private var saving = false
  @State private var confirmCreate = false
  @State private var copied = false
  @State private var error: String?

  private var tokenName: String { name.trimmingCharacters(in: .whitespacesAndNewlines) }
  private var validName: Bool {
    (1...80).contains(tokenName.unicodeScalars.count)
      && !tokenName.unicodeScalars.contains { $0.properties.generalCategory == .control }
  }

  var body: some View {
    NavigationStack {
      Group {
        if let issued {
          Form {
            Section {
              if scenePhase == .active {
                Text(issued.token).font(.system(.footnote, design: .monospaced))
                  .privacySensitive()
                  .accessibilityIdentifier("nativeMCPOneTimeToken")
                Button(copied ? "已複製" : "複製 Token", systemImage: "doc.on.doc") {
                  UIPasteboard.general.setItems(
                    [[UTType.utf8PlainText.identifier: issued.token]],
                    options: [.expirationDate: Date().addingTimeInterval(300)])
                  copied = true
                }
              }
            } header: {
              Text(issued.credential.name)
            } footer: {
              Text("Token 只會在這裏顯示一次。請複製到 MCP 客戶端的秘密憑證欄。")
            }
          }
        } else {
          fields
        }
      }
      .navigationTitle(issued == nil ? "建立個人 Token" : "個人 Token 已建立")
      .navigationBarTitleDisplayMode(.inline)
      .toolbar {
        ToolbarItem(placement: .cancellationAction) {
          Button(issued == nil ? "取消" : "完成") { dismiss() }
            .disabled(saving)
            .accessibilityIdentifier("nativeMCPTokenClose")
        }
        if issued == nil {
          ToolbarItem(placement: .confirmationAction) {
            if saving {
              ProgressView()
            } else {
              Button("建立 Token") {
                editingName = false
                confirmCreate = true
              }
              .disabled(!validName)
              .accessibilityIdentifier("nativeMCPSubmitToken")
            }
          }
        }
      }
    }
    .interactiveDismissDisabled(saving)
    .alert("建立個人 Token？", isPresented: $confirmCreate) {
      Button("建立") { Task { await create() } }
        .accessibilityIdentifier("nativeMCPConfirmToken")
      Button("取消", role: .cancel) {}
    } message: {
      Text("為「\(username)」建立 \(days) 日有效的「\(tokenName)」。")
    }
  }

  private var fields: some View {
    Form {
      Section {
        LabeledContent("帳戶", value: username)
        TextField("名稱", text: $name)
          .focused($editingName)
          .submitLabel(.done)
          .onSubmit { editingName = false }
          .accessibilityIdentifier("nativeMCPTokenName")
        Picker("檔案權限", selection: $preset) {
          Text("唯讀").tag(Preset.read)
          Text("跟隨帳戶檔案權限").tag(Preset.inherit)
        }
        Picker("有效期", selection: $days) {
          ForEach([7, 14, 30, 90], id: \.self) { Text("\($0) 日").tag($0) }
        }
      }
      Section {
        ForEach(MCPScope.optional.filter { $0 != .admin || allowsAdmin }) { scope in
          Toggle(
            scope.title,
            isOn: Binding(
              get: { scopes.contains(scope) },
              set: { enabled in
                if enabled { scopes.insert(scope) } else { scopes.remove(scope) }
              })
          )
          .accessibilityIdentifier(scope.wireValue)
        }
      } header: {
        Text("其他操作")
      } footer: {
        Text("Token 只可在所選範圍及帳戶本身的權限內操作。永久清理仍須經 Finder 網頁確認。")
      }
      if let error { Text(error).foregroundStyle(.red) }
    }
    .disabled(saving)
  }

  private func create() async {
    guard validName, !saving else { return }
    saving = true
    error = nil
    defer { saving = false }
    do {
      issued = try await issue([
        "name": tokenName,
        "preset": preset.rawValue,
        "expires_in_days": days,
        "extra_scopes": MCPScope.optional.filter { scopes.contains($0) }.map(\.wireValue),
      ])
    } catch is CancellationError {
      return
    } catch {
      self.error = "未能取得新 Token。請先返回清單核對。\(error.localizedDescription)"
    }
  }
}
