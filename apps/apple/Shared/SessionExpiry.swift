import Foundation

enum SessionExpiry {
  // The server verifies the signed token. Its exp claim also tells each client when to lock its UI.
  static func date(in token: String) -> Date? {
    struct Claims: Decodable {
      let exp: Double
      let iat: Double?
    }
    let segments = token.split(separator: ".", omittingEmptySubsequences: false)
    guard segments.count == 3 else { return nil }
    var body = String(segments[1]).replacingOccurrences(of: "-", with: "+")
      .replacingOccurrences(of: "_", with: "/")
    body += String(repeating: "=", count: (4 - body.utf8.count % 4) % 4)
    guard let data = Data(base64Encoded: body),
      let claim = try? JSONDecoder().decode(Claims.self, from: data), claim.exp.isFinite
    else { return nil }
    let deadline = claim.iat.map { min($0 + 14 * 24 * 3600, claim.exp) } ?? claim.exp
    return Date(timeIntervalSince1970: deadline)
  }
}
