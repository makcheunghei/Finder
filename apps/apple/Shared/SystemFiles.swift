import CryptoKit
import FileProvider
import Foundation

struct ProviderAccount: Codable, Equatable {
  static let preference = "finder.files.account"
  let base: URL
  let user: String
  let indexKey: Data
  static func session(base: URL, user: String) -> Self {
    if let current, current.base == base && current.user == user { return current }
    let key = SymmetricKey(size: .bits256)
    return .init(base: base, user: user, indexKey: key.withUnsafeBytes { Data($0) })
  }
  var key: String { base.absoluteString + "\n" + user }
  var identifier: NSFileProviderDomainIdentifier {
    NSFileProviderDomainIdentifier(
      rawValue: SHA256.hash(data: Data(key.utf8) + indexKey).map { String(format: "%02x", $0) }
        .joined())
  }
  static var current: Self? {
    guard let value = Credentials.load(preference) else { return nil }
    return try? JSONDecoder().decode(Self.self, from: Data(value.utf8))
  }
  static func activate(_ account: Self?) throws {
    if let account {
      let data = try JSONEncoder().encode(account)
      try Credentials.save(String(decoding: data, as: UTF8.self), account: preference)
    } else {
      Credentials.remove(preference)
    }
  }
}

enum ExportNames {
  static func valid(_ name: String) -> Bool {
    !name.isEmpty && name != "." && name != ".." && !name.contains("/") && !name.contains("\0")
  }
  static func available(_ name: String, used: Set<String>) -> String {
    let path = name as NSString
    var candidate = name
    var index = 2
    while used.contains(candidate.lowercased()) {
      let ext = path.pathExtension
      candidate = path.deletingPathExtension + " \(index)" + (ext.isEmpty ? "" : "." + ext)
      index += 1
    }
    return candidate
  }
}

struct SystemFileJob: Decodable {
  struct Conflict: Decodable { let token: String, source: String, path: String, choices: [String] }
  let conflict: Conflict?
  let id: String, state: String
  let code: Int?, reason: String?
}
struct RemoteFolder: Hashable {
  let source: String, path: String
  func child(_ name: String) -> Self {
    Self(source: source, path: (path == "/" ? "/" : path + "/") + name)
  }
  var parent: Self {
    Self(source: source, path: path == "/" ? "/" : (path as NSString).deletingLastPathComponent)
  }
}

final class SystemFileService {
  let account: ProviderAccount
  private let network: URLSession
  init(_ account: ProviderAccount) {
    self.account = account
    let config = URLSessionConfiguration.ephemeral
    config.httpShouldSetCookies = false
    config.timeoutIntervalForRequest = 35
    network = URLSession(configuration: config, delegate: SameServer(), delegateQueue: nil)
  }
  deinit { network.finishTasksAndInvalidate() }
  func checkAccount() throws {
    guard account == ProviderAccount.current, let token = Credentials.load(account.key),
      let deadline = SessionExpiry.date(in: token), deadline > Date()
    else {
      throw NSFileProviderError(.notAuthenticated)
    }
  }
  private func request(_ route: String, _ query: [String: String]) throws -> URLRequest {
    try checkAccount()
    guard let token = Credentials.load(account.key),
      var parts = URLComponents(
        url: account.base.appending(path: "api").appending(path: route),
        resolvingAgainstBaseURL: false)
    else { throw NSFileProviderError(.notAuthenticated) }
    if !query.isEmpty {
      parts.queryItems = query.map { URLQueryItem(name: $0.key, value: $0.value) }
    }
    guard let url = parts.url else { throw URLError(.badURL) }
    var request = URLRequest(url: url)
    request.setValue("Bearer " + token, forHTTPHeaderField: "Authorization")
    return request
  }
  private func validate(_ response: URLResponse, data: Data = Data()) throws {
    guard let http = response as? HTTPURLResponse else { throw URLError(.badServerResponse) }
    if !(200..<300).contains(http.statusCode) {
      let json = (try? JSONSerialization.jsonObject(with: data)) as? [String: Any]
      throw ServiceError(
        status: http.statusCode,
        message: json?["message"] as? String
          ?? HTTPURLResponse.localizedString(forStatusCode: http.statusCode))
    }
  }
  func send(
    _ route: String, _ method: String = "GET", _ query: [String: String] = [:],
    _ bytes: Data? = nil, json: [String: Any]? = nil
  ) async throws -> Data {
    var req = try request(route, query)
    req.httpMethod = method
    req.httpBody = bytes
    if let json {
      req.httpBody = try JSONSerialization.data(withJSONObject: json)
      req.setValue("application/json", forHTTPHeaderField: "Content-Type")
    }
    let (data, response) = try await network.data(for: req)
    try validate(response, data: data)
    try checkAccount()
    return data
  }
  func scopes() async throws -> [SourceScope] {
    struct Disk: Decodable { let readOnly: Bool? }
    async let user = send("users", "GET", ["username": "self"])
    async let disks = send("settings/sources")
    let profile = try JSONDecoder().decode(Profile.self, from: await user)
    let settings = try JSONDecoder().decode([String: Disk].self, from: await disks)
    return (profile.scopes ?? []).filter { $0.permissions.view == true }.map { scope in
      guard settings[scope.name]?.readOnly == true else { return scope }
      return SourceScope(
        name: scope.name,
        permissions: .init(
          view: true, create: false, modify: false, delete: false,
          download: scope.permissions.download))
    }
  }
  func list(_ folder: RemoteFolder) async throws -> [Entry] {
    let data = try await send(
      "resources", "GET",
      [
        "source": folder.source, "path": folder.path, "viewTokens": "false",
        "skipExtendedAttrs": "true",
      ])
    let listing = try JSONDecoder().decode(Listing.self, from: data)
    return (listing.folders ?? []) + (listing.files ?? [])
  }
  func download(_ file: RemoteFolder, to directory: URL) async throws -> URL {
    let req = try request("resources/download", ["source": file.source, "file": file.path])
    let (temp, response) = try await network.download(for: req)
    defer { try? FileManager.default.removeItem(at: temp) }
    try validate(response)
    try checkAccount()
    let result = directory.appendingPathComponent(UUID().uuidString)
    try FileManager.default.moveItem(at: temp, to: result)
    return result
  }
  func submit(_ kind: String, items: [[String: Any]], requestID: String) async throws
    -> SystemFileJob
  {
    let data = try await send(
      "finder/jobs", "POST", json: ["kind": kind, "items": items, "requestId": requestID])
    return try JSONDecoder().decode(SystemFileJob.self, from: data)
  }
  func wait(_ job: SystemFileJob, resolve: ((SystemFileJob.Conflict) async throws -> Void)? = nil)
    async throws
  {
    var current = job
    while current.state != "completed" {
      if let conflict = current.conflict, let resolve {
        try await resolve(conflict)
        current = try JSONDecoder().decode(
          SystemFileJob.self, from: await send("finder/jobs/" + job.id))
        continue
      }
      switch current.state {
      case "queued", "preparing", "running", "restarting", "waiting", "paused", "pausing":
        try await Task.sleep(for: .milliseconds(220))
        current = try JSONDecoder().decode(
          SystemFileJob.self, from: await send("finder/jobs/" + job.id))
      default:
        throw ServiceError(
          status: current.code ?? 409,
          message: current.reason.flatMap { $0.isEmpty ? nil : $0 } ?? "伺服器未能完成儲存。")
      }
    }
  }
  func createFolder(_ target: RemoteFolder, requestID: String) async throws {
    try await wait(
      submit(
        "mkdir", items: [["toSource": target.source, "toPath": target.path]], requestID: requestID))
  }
  func upload(
    _ entries: [UploadSource], into folder: RemoteFolder, requestID: String,
    received: @escaping (Int64) -> Void = { _ in }
  ) async throws {
    let items: [[String: Any]] = entries.map {
      [
        "toSource": folder.source, "toPath": folder.child($0.relative).path,
        "directory": $0.directory, "size": $0.size,
      ]
    }
    let job = try await submit("upload", items: items, requestID: requestID)
    if job.state != "completed" {
      try await FinderUpload.supply(
        job.id, entries: entries, verify: true,
        send: { route, method, query, data in
          try await self.send(route, method, query, data)
        }, received: received)
    }
    try await wait(job)
  }
}
