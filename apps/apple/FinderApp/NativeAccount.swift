import Foundation

struct NativeAccount: Codable, Identifiable, Equatable {
  let server: URL
  let username: String
  var offeredBiometrics = false
  var credentialID: String?
  var keyTag: String?
  var accessFingerprint: String?
  var id: String { server.absoluteString + "\n" + username }

  static func saved() -> [Self] {
    guard let data = UserDefaults.standard.data(forKey: "nativeAccounts") else { return [] }
    return (try? JSONDecoder().decode([Self].self, from: data)) ?? []
  }

  static func persist(_ accounts: [Self]) {
    UserDefaults.standard.set(try? JSONEncoder().encode(accounts), forKey: "nativeAccounts")
  }
}
