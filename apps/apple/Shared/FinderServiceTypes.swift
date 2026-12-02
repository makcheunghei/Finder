import Foundation
import Security

struct FileRights: Codable, Equatable {
  let view: Bool?
  let create: Bool?
  let modify: Bool?
  let delete: Bool?
  let download: Bool?
}

struct SourceScope: Decodable, Identifiable {
  let name: String
  let permissions: FileRights
  var id: String { name }
}

struct Profile: Decodable {
  struct Permissions: Decodable {
    var share: Bool?
    var admin: Bool?
  }
  struct SidebarLink: Decodable {
    var name: String?
    var sourceName: String?
    var target: String?
    var category: String?
  }
  var permissions: Permissions?
  var showHidden: Bool?
  var sidebarLinks: [SidebarLink]?
  let username: String
  let scopes: [SourceScope]?
}

struct Entry: Codable, Identifiable, Hashable {
  let name: String
  let type: String
  let size: Int64
  let modified: String?
  var created: String?
  var hasPreview: Bool?
  var isFolder: Bool { type == "directory" }
  var id: String { name }
}

struct Listing: Decodable {
  let files: [Entry]?
  let folders: [Entry]?
}
struct Removed: Decodable, Identifiable {
  let trashId: String
  let source: String
  let originalPath: String
  let deletedAt: String
  let size: Int64
  let isDir: Bool
  var id: String { trashId }
}
struct TrashPage: Decodable {
  let items: [Removed]
  let nextCursor: String?
}

struct ServiceError: LocalizedError {
  let status: Int
  let message: String
  var errorDescription: String? { message }
}

enum Credentials {
  static var namespace: String {
    Bundle.main.object(forInfoDictionaryKey: "FinderKeychainNamespace") as? String ?? "WebFinder"
  }

  static func query(_ account: String) -> [String: Any] {
    var request: [String: Any] = [
      kSecClass as String: kSecClassGenericPassword,
      kSecAttrService as String: namespace + ".session",
      kSecAttrAccount as String: account,
    ]
    if let group = Bundle.main.object(forInfoDictionaryKey: "FinderSharedKeychainGroup") as? String {
      request[kSecAttrAccessGroup as String] = group
    }
    return request
  }
  static func load(_ account: String) -> String? {
    var query = query(account)
    query[kSecReturnData as String] = true
    var item: CFTypeRef?
    guard SecItemCopyMatching(query as CFDictionary, &item) == errSecSuccess,
      let data = item as? Data
    else { return nil }
    return String(data: data, encoding: .utf8)
  }
  static func save(_ token: String, account: String) throws {
    let key = query(account)
    let data = Data(token.utf8)
    var status = SecItemUpdate(key as CFDictionary, [kSecValueData as String: data] as CFDictionary)
    if status == errSecItemNotFound {
      var item = key
      item[kSecValueData as String] = data
      item[kSecAttrAccessible as String] = kSecAttrAccessibleWhenUnlockedThisDeviceOnly
      status = SecItemAdd(item as CFDictionary, nil)
    }
    guard status == errSecSuccess else {
      throw ServiceError(status: Int(status), message: "無法安全保存登入狀態。")
    }
  }
  static func remove(_ account: String) { SecItemDelete(query(account) as CFDictionary) }
}

final class SameServer: NSObject, URLSessionTaskDelegate, @unchecked Sendable {
  func urlSession(
    _ session: URLSession, task: URLSessionTask,
    willPerformHTTPRedirection response: HTTPURLResponse, newRequest request: URLRequest,
    completionHandler: @escaping (URLRequest?) -> Void
  ) { completionHandler(nil) }
}
