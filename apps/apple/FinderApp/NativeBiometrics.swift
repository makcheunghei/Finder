import CryptoKit
import Foundation
import LocalAuthentication
import Security

enum NativeBiometrics {
  struct Kind {
    let name: String
    let symbol: String
  }

  static var kind: Kind? {
    let context = LAContext()
    guard context.canEvaluatePolicy(.deviceOwnerAuthenticationWithBiometrics, error: nil) else {
      return nil
    }
    switch context.biometryType {
    case .faceID: return Kind(name: "Face ID", symbol: "faceid")
    case .touchID: return Kind(name: "Touch ID", symbol: "touchid")
    default: return nil
    }
  }

  static func publicKey(tag: String) throws -> String {
    #if targetEnvironment(simulator)
      // Simulator has no Secure Enclave. Keep its software test key in the app-only keychain.
      let key = P256.Signing.PrivateKey()
      var item = try simulatorItem(tag)
      item[kSecValueData as String] = key.rawRepresentation
      var error: Unmanaged<CFError>?
      guard
        let acl = SecAccessControlCreateWithFlags(
          nil, kSecAttrAccessibleWhenUnlockedThisDeviceOnly,
          .biometryCurrentSet, &error)
      else {
        throw (error?.takeRetainedValue() as Error?) ?? URLError(.userAuthenticationRequired)
      }
      item[kSecAttrAccessControl as String] = acl
      try check(SecItemAdd(item as CFDictionary, nil))
      return encode(key.publicKey.x963Representation)
    #else
      var error: Unmanaged<CFError>?
      guard
        let acl = SecAccessControlCreateWithFlags(
          nil, kSecAttrAccessibleWhenUnlockedThisDeviceOnly,
          [.biometryCurrentSet, .privateKeyUsage], &error)
      else { throw failure(error) }
      let attributes: [String: Any] = [
        kSecAttrKeyType as String: kSecAttrKeyTypeECSECPrimeRandom,
        kSecAttrKeySizeInBits as String: 256,
        kSecAttrTokenID as String: kSecAttrTokenIDSecureEnclave,
        kSecPrivateKeyAttrs as String: [
          kSecAttrAccessGroup as String: try RememberedLogins.privateGroup(),
          kSecAttrApplicationTag as String: Data(tag.utf8),
          kSecAttrIsPermanent as String: true, kSecAttrAccessControl as String: acl,
        ] as [String: Any],
      ]
      guard let key = SecKeyCreateRandomKey(attributes as CFDictionary, &error),
        let publicKey = SecKeyCopyPublicKey(key),
        let bytes = SecKeyCopyExternalRepresentation(publicKey, &error)
      else { throw failure(error) }
      return encode(bytes as Data)
    #endif
  }

  static func sign(_ challenge: String, tag: String, account: NativeAccount) async throws -> String
  {
    var base64 = challenge.replacingOccurrences(of: "-", with: "+").replacingOccurrences(
      of: "_", with: "/")
    base64 += String(repeating: "=", count: (4 - base64.count % 4) % 4)
    guard let message = Data(base64Encoded: base64), message.count >= 16 else {
      throw URLError(.cannotParseResponse)
    }
    let context = LAContext()
    defer { context.invalidate() }
    context.localizedFallbackTitle = ""
    let reason =
      "驗證 \(account.username) 在 \(account.server.host ?? account.server.absoluteString) 的 Finder 登入。"
    guard
      try await context.evaluatePolicy(
        .deviceOwnerAuthenticationWithBiometrics, localizedReason: reason)
    else { throw CancellationError() }
    #if targetEnvironment(simulator)
      var query = try simulatorItem(tag)
      query[kSecUseAuthenticationContext as String] = context
      query[kSecReturnData as String] = true
      var value: CFTypeRef?
      try check(SecItemCopyMatching(query as CFDictionary, &value))
      guard let data = value as? Data else { throw URLError(.cannotDecodeRawData) }
      return encode(
        try P256.Signing.PrivateKey(rawRepresentation: data).signature(for: message)
          .derRepresentation)
    #else
      var query = try privateKeyQuery(tag)
      query[kSecReturnRef as String] = true
      query[kSecUseAuthenticationContext as String] = context
      var value: CFTypeRef?
      try check(SecItemCopyMatching(query as CFDictionary, &value))
      guard let value, CFGetTypeID(value) == SecKeyGetTypeID() else {
        throw URLError(.cannotDecodeRawData)
      }
      var error: Unmanaged<CFError>?
      guard
        let signature = SecKeyCreateSignature(
          value as! SecKey, .ecdsaSignatureMessageX962SHA256, message as CFData, &error)
      else { throw failure(error) }
      return encode(signature as Data)
    #endif
  }

  static func remove(_ tag: String) {
    #if targetEnvironment(simulator)
      guard let query = try? simulatorItem(tag) else { return }
    #else
      guard let query = try? privateKeyQuery(tag) else { return }
    #endif
    SecItemDelete(query as CFDictionary)
  }

  #if targetEnvironment(simulator)
    private static func simulatorItem(_ tag: String) throws -> [String: Any] {
      [
        kSecClass as String: kSecClassGenericPassword,
        kSecAttrService as String: Credentials.namespace + ".simulator-signing-key",
        kSecAttrAccessGroup as String: try RememberedLogins.privateGroup(),
        kSecAttrAccount as String: tag,
      ]
    }
  #else
    private static func privateKeyQuery(_ tag: String) throws -> [String: Any] {
      [
        kSecClass as String: kSecClassKey, kSecAttrKeyClass as String: kSecAttrKeyClassPrivate,
        kSecAttrKeyType as String: kSecAttrKeyTypeECSECPrimeRandom,
        kSecAttrAccessGroup as String: try RememberedLogins.privateGroup(),
        kSecAttrApplicationTag as String: Data(tag.utf8),
      ]
    }
    private static func failure(_ error: Unmanaged<CFError>?) -> Error {
      if let error { return error.takeRetainedValue() as Error }
      return ServiceError(status: 0, message: "無法使用此裝置的生物認證私鑰。")
    }
  #endif

  private static func check(_ status: OSStatus) throws {
    guard status == errSecSuccess else {
      throw NSError(domain: NSOSStatusErrorDomain, code: Int(status))
    }
  }

  private static func encode(_ data: Data) -> String {
    data.base64EncodedString().replacingOccurrences(of: "+", with: "-")
      .replacingOccurrences(of: "/", with: "_").replacingOccurrences(of: "=", with: "")
  }
}
