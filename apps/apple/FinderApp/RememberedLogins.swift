import Foundation
import Security

enum RememberedLogins {
  struct Login {
    let username: String
    let password: String
  }

  static func privateGroup() throws -> String {
    guard let group = Bundle.main.object(forInfoDictionaryKey: "FinderSavedLoginGroup") as? String,
      !group.isEmpty
    else { throw ServiceError(status: 0, message: "無法存取本機的帳密鑰匙圈。") }
    return group
  }

  private static func query(server: URL, username: String? = nil) throws -> [String: Any] {
    var query: [String: Any] = [
      kSecClass as String: kSecClassGenericPassword,
      kSecAttrAccessGroup as String: try privateGroup(),
      kSecAttrService as String: Credentials.namespace + ".saved-login/" + server.absoluteString,
      kSecAttrSynchronizable as String: false,
    ]
    if let username { query[kSecAttrAccount as String] = username }
    return query
  }

  static func lookup(server: URL, username: String) -> Login? {
    guard !username.isEmpty, var request = try? query(server: server, username: username) else {
      return nil
    }
    request[kSecReturnData as String] = true
    var result: CFTypeRef?
    guard SecItemCopyMatching(request as CFDictionary, &result) == errSecSuccess,
      let data = result as? Data, let password = String(data: data, encoding: .utf8)
    else { return nil }
    return Login(username: username, password: password)
  }

  static func mostRecent(on server: URL) -> Login? {
    guard var request = try? query(server: server) else { return nil }
    request[kSecReturnAttributes as String] = true
    request[kSecMatchLimit as String] = kSecMatchLimitAll
    var result: CFTypeRef?
    guard SecItemCopyMatching(request as CFDictionary, &result) == errSecSuccess,
      let entries = result as? [[String: Any]]
    else { return nil }
    let recent = entries.max {
      ($0[kSecAttrModificationDate as String] as? Date ?? .distantPast)
        < ($1[kSecAttrModificationDate as String] as? Date ?? .distantPast)
    }
    guard let username = recent?[kSecAttrAccount as String] as? String else { return nil }
    return lookup(server: server, username: username)
  }

  static func save(server: URL, username: String, password: String) throws {
    var request = try query(server: server, username: username)
    let values: [String: Any] = [
      kSecValueData as String: Data(password.utf8),
      kSecAttrAccessible as String: kSecAttrAccessibleWhenUnlockedThisDeviceOnly,
    ]
    var status = SecItemUpdate(request as CFDictionary, values as CFDictionary)
    if status == errSecItemNotFound {
      request.merge(values) { _, value in value }
      status = SecItemAdd(request as CFDictionary, nil)
    }
    guard status == errSecSuccess else {
      throw ServiceError(status: Int(status), message: "無法記住帳號及密碼。")
    }
  }

  static func forget(server: URL, username: String) throws {
    let status = SecItemDelete(try query(server: server, username: username) as CFDictionary)
    guard status == errSecSuccess || status == errSecItemNotFound else {
      throw ServiceError(status: Int(status), message: "無法移除已儲存的帳號及密碼。")
    }
  }
}

extension RememberedLogins {
  // Extensions receive a mirror of the active bearer only.
  private static func sessionQuery(_ account: NativeAccount) throws -> [String: Any] {
    [
      kSecClass as String: kSecClassGenericPassword,
      kSecAttrAccessGroup as String: try privateGroup(),
      kSecAttrService as String: Credentials.namespace + ".private-session",
      kSecAttrAccount as String: account.id,
    ]
  }
  static func session(_ account: NativeAccount) -> String? {
    guard var query = try? sessionQuery(account) else { return nil }
    query[kSecReturnData as String] = true
    var result: CFTypeRef?
    guard SecItemCopyMatching(query as CFDictionary, &result) == errSecSuccess,
      let data = result as? Data
    else { return nil }
    return String(data: data, encoding: .utf8)
  }
  static func storeSession(_ token: String, for account: NativeAccount) throws {
    let query = try sessionQuery(account)
    let data = Data(token.utf8)
    var status = SecItemUpdate(
      query as CFDictionary, [kSecValueData as String: data] as CFDictionary)
    if status == errSecItemNotFound {
      var item = query
      item[kSecValueData as String] = data
      item[kSecAttrAccessible as String] = kSecAttrAccessibleWhenUnlockedThisDeviceOnly
      status = SecItemAdd(item as CFDictionary, nil)
    }
    guard status == errSecSuccess else {
      throw NSError(domain: NSOSStatusErrorDomain, code: Int(status))
    }
  }
  static func dropSession(_ account: NativeAccount) {
    guard let query = try? sessionQuery(account) else { return }
    SecItemDelete(query as CFDictionary)
  }
}
