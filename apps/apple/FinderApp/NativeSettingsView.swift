import SwiftUI

private struct ManagedSource: Decodable, Identifiable {
  let name: String
  let readOnly: Bool
  var id: String { name }
}

private struct ManagedScope: Codable, Identifiable {
  var name: String
  var scope: String
  var permissions: Grants
  var id: String { name }

  struct Grants: Codable {
    var view = true
    var download = false
    var create = false
    var modify = false
    var delete = false
  }
}

private struct ManagedUser: Decodable, Identifiable {
  let id: String
  let username: String
  let admin: Bool
  let current: Bool
  let scopes: [ManagedScope]
}

private struct ManagedDirectory: Decodable {
  var users: [ManagedUser]
  let sources: [ManagedSource]
}

private struct RetentionRule: Codable, Identifiable, Equatable {
  var name: String
  var enabled: Bool
  var days: Int
  var id: String { name }
}

struct NativeSettingsView: View {
  @Environment(FinderWorkspace.self) private var work
  @Environment(FinderClient.self) private var client
  @Environment(\.dismiss) private var dismiss
  @State private var directory: ManagedDirectory?
  @State private var retention: [RetentionRule] = []
  @State private var actorPasswordRequired = true
  @State private var error = ""
  @State private var reload = 0

  var body: some View {
    NavigationStack {
      List {
        Section("一般") {
          LabeledContent("目前帳戶", value: work.user.username)
          Toggle(
            "顯示隱藏檔案",
            isOn: Binding(
              get: { work.hidden },
              set: { value in
                if work.hidden != value { work.toggleHidden() }
              }))
        }
        Section("可見來源") {
          ForEach(work.sources) { source in
            let rights = source.permissions
            let labels = [
              (rights.view, "瀏覽"), (rights.download, "下載"), (rights.create, "新增"),
              (rights.modify, "修改"), (rights.delete, "刪除"),
            ]
            VStack(alignment: .leading, spacing: 3) {
              Text(source.name)
              Text(labels.compactMap { $0.0 == true ? $0.1 : nil }.joined(separator: "、"))
                .font(.caption).foregroundStyle(.secondary)
            }
          }
        }
        if work.user.permissions?.admin == true {
          if !error.isEmpty {
            Section {
              Text(error)
              Button("重新載入") { reload += 1 }
            }
          } else if let directory {
            Section("管理") {
              NavigationLink("帳戶與權限") {
                ManagedAccounts(
                  users: Binding(
                    get: { self.directory?.users ?? [] }, set: { self.directory?.users = $0 }),
                  sources: directory.sources, actorPasswordRequired: actorPasswordRequired)
              }
            }
            Section("回收筒") {
              ForEach(retention) { rule in
                NavigationLink {
                  RetentionSettings(rule: rule) { updated in
                    if let index = retention.firstIndex(where: { $0.name == updated.name }) {
                      retention[index] = updated
                    }
                  }
                } label: {
                  LabeledContent(rule.name, value: rule.enabled ? "保留 \(rule.days) 日" : "手動清理")
                }.accessibilityIdentifier("settings-retention-" + rule.name)
              }
            }
          } else {
            Section { ProgressView("載入管理設定⋯") }
          }
        }
      }
      .navigationTitle("設定")
      .toolbar { ToolbarItem(placement: .confirmationAction) { Button("完成") { dismiss() } } }
      .task(id: reload) { await loadSettings() }
    }
  }

  private func loadSettings() async {
    guard work.user.permissions?.admin == true else { return }
    struct Status: Decodable { let requiresActorPassword: Bool }
    struct Retention: Decodable { let sources: [RetentionRule] }
    error = ""
    do {
      async let accounts = client.send("finder/admin/users")
      async let policies = client.send("finder/admin/retention")
      async let status = client.send("finder/admin/status")
      let (accountBytes, policyBytes, statusBytes) = try await (accounts, policies, status)
      try Task.checkCancellation()
      let decoder = JSONDecoder()
      let users = try decoder.decode(ManagedDirectory.self, from: accountBytes)
      let policiesResult = try decoder.decode(Retention.self, from: policyBytes)
      actorPasswordRequired = try decoder.decode(Status.self, from: statusBytes)
        .requiresActorPassword
      retention = policiesResult.sources
      directory = users
    } catch {
      if !Task.isCancelled { self.error = error.localizedDescription }
    }
  }
}

private struct ManagedAccounts: View {
  @Binding var users: [ManagedUser]
  let sources: [ManagedSource]
  let actorPasswordRequired: Bool
  @State private var search = ""

  var body: some View {
    List {
      NavigationLink {
        editor(nil)
      } label: {
        Label("新增普通帳戶", systemImage: "person.badge.plus")
      }
      ForEach(
        users.filter { search.isEmpty || $0.username.localizedCaseInsensitiveContains(search) }
      ) { member in
        NavigationLink {
          editor(member)
        } label: {
          LabeledContent(member.username, value: member.admin ? "管理員" : "普通帳戶")
        }.accessibilityIdentifier("settings-member-" + member.username)
      }
    }
    .navigationTitle("帳戶與權限")
    .searchable(text: $search, prompt: "搜尋帳戶")
  }

  private func editor(_ member: ManagedUser?) -> some View {
    MemberSettings(member: member, sources: sources, actorPasswordRequired: actorPasswordRequired) {
      item, deleted in
      users.removeAll { $0.id == item.id }
      if !deleted {
        users.append(item)
        users.sort { $0.username.localizedStandardCompare($1.username) == .orderedAscending }
      }
    }
  }
}

private struct MemberSettings: View {
  let member: ManagedUser?
  let sources: [ManagedSource]
  let actorPasswordRequired: Bool
  let changed: (ManagedUser, Bool) -> Void
  @Environment(FinderClient.self) private var client
  @Environment(\.dismiss) private var dismiss
  @State private var username: String
  @State private var password = ""
  @State private var actorPassword = ""
  @State private var scopes: [String: ManagedScope]
  @State private var deleting = false
  @State private var confirming = false
  @State private var busy = false
  @State private var error = ""

  init(
    member: ManagedUser?, sources: [ManagedSource], actorPasswordRequired: Bool,
    changed: @escaping (ManagedUser, Bool) -> Void
  ) {
    self.member = member
    self.sources = sources
    self.actorPasswordRequired = actorPasswordRequired
    self.changed = changed
    _username = State(initialValue: member?.username ?? "")
    _scopes = State(
      initialValue: Dictionary(
        (member?.scopes ?? []).map { ($0.name, $0) },
        uniquingKeysWith: { first, _ in first }))
  }
  private var locked: Bool { member?.admin == true || member?.current == true }
  private var needsActor: Bool { actorPasswordRequired && !locked }
  var body: some View {
    Form {
      if member == nil {
        Section("新帳戶") {
          TextField("帳戶名稱", text: $username).textInputAutocapitalization(.never)
            .autocorrectionDisabled()
          SecureField("新帳戶密碼", text: $password)
            .textInputAutocapitalization(.never).autocorrectionDisabled()
        }
      }
      if deleting {
        Section { Text("刪除帳戶「\(username)」後，該帳戶會失去 Finder 存取權。") }
      } else {
        ForEach(sources) { source in
          Section(source.name + (source.readOnly ? "（唯讀）" : "")) {
            Toggle(
              "顯示此來源",
              isOn: Binding(
                get: { scopes[source.id]?.permissions.view == true },
                set: { visible in
                  scopes[source.id] =
                    visible
                    ? ManagedScope(name: source.name, scope: "/", permissions: .init()) : nil
                }))
            if scopes[source.id]?.permissions.view == true {
              TextField(
                "可見資料夾",
                text: Binding(
                  get: { scopes[source.id]?.scope ?? "/" },
                  set: { scopes[source.id]?.scope = $0 })
              ).textInputAutocapitalization(.never).autocorrectionDisabled()
              grant("下載", source, \.download)
              grant("新增", source, \.create, readOnly: source.readOnly)
              grant("修改", source, \.modify, readOnly: source.readOnly)
              grant("刪除", source, \.delete, readOnly: source.readOnly)
            }
          }.disabled(locked)
        }
      }
      if !error.isEmpty { Section { Text(error).foregroundStyle(.red) } }
      if !locked, member != nil {
        Section {
          if deleting {
            Button("確認刪除帳戶", role: .destructive, action: requestSave)
            Button("取消") {
              deleting = false
              error = ""
            }
          } else {
            Button("刪除帳戶…", role: .destructive) {
              deleting = true
              error = ""
            }
          }
        }
      }
    }
    .navigationTitle(member?.username ?? "新增普通帳戶")
    .toolbar {
      if !locked && !deleting {
        ToolbarItem(placement: .confirmationAction) {
          Button(member == nil ? "建立帳戶" : "儲存權限", action: requestSave)
            .disabled(busy || (member == nil && (username.isEmpty || password.isEmpty)))
        }
      }
    }
    .disabled(busy)
    .alert("確認管理員身分", isPresented: $confirming) {
      SecureField("目前管理員密碼", text: $actorPassword)
      Button("取消", role: .cancel) { actorPassword = "" }
      Button("確認") { Task { await save() } }.disabled(actorPassword.isEmpty)
    }
  }

  private func requestSave() {
    if needsActor {
      actorPassword = ""
      confirming = true
    } else {
      Task { await save() }
    }
  }

  private func grant(
    _ title: String, _ source: ManagedSource,
    _ key: WritableKeyPath<ManagedScope.Grants, Bool>, readOnly: Bool = false
  ) -> some View {
    Toggle(
      title,
      isOn: Binding(
        get: { !readOnly && scopes[source.id]?.permissions[keyPath: key] == true },
        set: { scopes[source.id]?.permissions[keyPath: key] = $0 })
    ).disabled(readOnly)
  }

  private func save() async {
    guard !busy, !locked else { return }
    busy = true
    error = ""
    defer { busy = false }
    do {
      let allowed = CharacterSet(
        charactersIn: "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-._~")
      let headers =
        needsActor
        ? ["X-Password": actorPassword.addingPercentEncoding(withAllowedCharacters: allowed) ?? ""]
        : [:]
      let updated: ManagedUser
      if deleting, let member {
        updated = member
        _ = try await client.send(
          "finder/admin/users/" + member.id, method: "DELETE", headers: headers)
      } else {
        let values = sources.compactMap { scopes[$0.id] }
        let scopeJSON = try JSONSerialization.jsonObject(with: JSONEncoder().encode(values))
        var body: [String: Any] = ["scopes": scopeJSON]
        if member == nil {
          body["username"] = username.trimmingCharacters(in: .whitespacesAndNewlines)
          body["password"] = password
        }
        let route = member.map { "finder/admin/users/" + $0.id + "/scopes" } ?? "finder/admin/users"
        let data = try await client.send(
          route, method: member == nil ? "POST" : "PUT", json: body, headers: headers)
        updated = try JSONDecoder().decode(ManagedUser.self, from: data)
      }
      password = ""
      actorPassword = ""
      dismiss()
      changed(updated, deleting)
    } catch { self.error = error.localizedDescription }
  }
}

private struct RetentionSettings: View {
  let original: RetentionRule
  let changed: (RetentionRule) -> Void
  @Environment(FinderClient.self) private var client
  @Environment(\.dismiss) private var dismiss
  @State private var enabled: Bool
  @State private var days: String
  @State private var confirm = false
  @State private var busy = false
  @State private var error = ""
  init(rule: RetentionRule, changed: @escaping (RetentionRule) -> Void) {
    original = rule
    self.changed = changed
    _enabled = State(initialValue: rule.enabled)
    _days = State(initialValue: String(rule.days))
  }
  private var valid: Bool { Int(days).map { (1...3650).contains($0) } == true }
  var body: some View {
    Form {
      Section {
        Toggle("自動清理回收筒", isOn: $enabled)
          .onChange(of: enabled) { _, value in
            if !value { days = String(original.days) }
          }
        if enabled { TextField("保留日數", text: $days).keyboardType(.numberPad) }
      } header: {
        Text(original.name)
      }
      if !error.isEmpty { Section { Text(error).foregroundStyle(.red) } }
      Section {
        Button("儲存規則") {
          if enabled && (!original.enabled || (Int(days) ?? 0) < original.days) {
            confirm = true
          } else {
            Task { await save() }
          }
        }.disabled(!valid || (enabled == original.enabled && Int(days) == original.days))
      }
    }.navigationTitle("回收筒").disabled(busy)
      .alert("套用永久清理規則？", isPresented: $confirm) {
        Button("取消", role: .cancel) {}
        Button("確認", role: .destructive) { Task { await save() } }
      } message: {
        Text("回收筒內已超過 \(days) 日的項目亦會永久清理。")
      }
  }
  private func save() async {
    guard !busy, let limit = Int(days), (1...3650).contains(limit) else { return }
    busy = true
    error = ""
    defer { busy = false }
    do {
      let data = try await client.send(
        "finder/admin/retention", method: "PUT",
        json: ["name": original.name, "enabled": enabled, "days": limit])
      changed(try JSONDecoder().decode(RetentionRule.self, from: data))
      dismiss()
    } catch { self.error = error.localizedDescription }
  }
}
