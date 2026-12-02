import CryptoKit
import Foundation

// The self endpoint also returns the server-side root of each source. A scope can
// keep its display name and every permission bit while moving to a different root.
enum NativeAccess {
  static func fingerprint(_ data: Data) throws -> String {
    guard let user = try JSONSerialization.jsonObject(with: data) as? [String: Any],
      let username = user["username"] as? String
    else { throw URLError(.cannotParseResponse) }
    let sources = (user["scopes"] as? [[String: Any]] ?? []).sorted {
      ($0["name"] as? String ?? "") < ($1["name"] as? String ?? "")
    }
    var access: [String: Any] = ["username": username, "scopes": sources]
    for field in [
      "id", "permissions", "requirePasswordChange", "disableViewingExt", "disablePreviewExt",
    ] {
      access[field] = user[field]
    }
    let bytes = try JSONSerialization.data(withJSONObject: access, options: .sortedKeys)
    return SHA256.hash(data: bytes).map { String(format: "%02x", $0) }.joined()
  }
}
