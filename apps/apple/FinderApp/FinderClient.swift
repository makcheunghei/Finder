import AVFoundation
import Foundation
import ImageIO
import Observation
import Security
import UIKit

@MainActor @Observable final class NativeSessionHost {
  var current: FinderClient
  init() {
    current = FinderClient()
    current.host = self
  }
}

@MainActor @Observable final class FinderClient {
  private(set) var avatarImage: UIImage?
  private(set) var updatingAvatar = false
  private var avatarRevision = UUID()
  @ObservationIgnored private var avatarRead: Task<Void, Never>?
  private(set) var profile: Profile?
  private(set) var base: URL?
  private var token: String?
  private(set) var expiresAt: Date?
  private(set) var connectionIssue: String?
  private(set) var signInNotice: String?
  private var expiryTask: Task<Void, Never>?
  private(set) var sessionGeneration = UUID()
  private let session: URLSession
  private let decoder = JSONDecoder()
  @ObservationIgnored private let thumbnails = NSCache<NSString, UIImage>()

  private static let cleanupOrphans: Void = {
    // A process killed by the system cannot receive the activity's dismissal callback.
    let storage = FileManager.default
    if let contents = try? storage.contentsOfDirectory(
      at: storage.temporaryDirectory, includingPropertiesForKeys: [.creationDateKey])
    {
      let cutoff = Date().addingTimeInterval(-86400)
      for url in contents {
        let name = url.lastPathComponent
        if ["FinderPreviews-", "Finder-"].contains(where: {
          name.hasPrefix($0) && UUID(uuidString: String(name.dropFirst($0.count))) != nil
        }) {
          try? storage.removeItem(at: url)
        } else if name.hasPrefix("FinderShare-"),
          let created = try? url.resourceValues(forKeys: [.creationDateKey]).creationDate,
          created < cutoff
        {
          try? storage.removeItem(at: url)
        }
      }
    }
  }()

  init() {
    _ = Self.cleanupOrphans
    thumbnails.totalCostLimit = 16 * 1024 * 1024
    let config = URLSessionConfiguration.ephemeral
    config.urlCache = nil
    config.httpCookieStorage = nil
    config.httpShouldSetCookies = false
    config.timeoutIntervalForRequest = 35
    session = URLSession(configuration: config, delegate: SameServer(), delegateQueue: nil)
  }

  static func serverURL(_ address: String) throws -> URL {
    guard
      var parts = URLComponents(string: address.trimmingCharacters(in: .whitespacesAndNewlines)),
      ["https", "http"].contains(parts.scheme?.lowercased()), parts.host != nil,
      parts.user == nil, parts.password == nil, parts.fragment == nil, parts.query == nil
    else {
      throw ServiceError(status: 0, message: "請輸入包括 https:// 的伺服器位址。")
    }
    if !parts.path.hasSuffix("/") { parts.path += "/" }
    guard let url = parts.url else { throw URLError(.badURL) }
    return url
  }

  weak var host: NativeSessionHost?
  private(set) var accounts = NativeAccount.saved()
  private(set) var activeAccount: NativeAccount?
  private(set) var nativeBiometricSupported = false
  private(set) var recentPasswordUntil: Date?
  var enrollmentOffer = false
  var renewedUntil: Date?
  private var retired = false
  private var authAttempt = UUID()
  private var rotatingBearer: String?
  private var accessCheck: Task<Void, Never>?
  private let previewRoot = FileManager.default.temporaryDirectory.appending(
    path: "FinderPreviews-" + UUID().uuidString)
  private var exportDirectories = Set<URL>()

  func rememberAccount(_ account: NativeAccount) {
    accounts.removeAll { $0.id == account.id }
    accounts.insert(account, at: 0)
    NativeAccount.persist(accounts)
    if activeAccount?.id == account.id { activeAccount = account }
  }

  func resume() async {
    guard !retired, profile == nil, let address = UserDefaults.standard.string(forKey: "server"),
      let username = UserDefaults.standard.string(forKey: "account"),
      let server = try? Self.serverURL(address)
    else { return }
    let account = accountFor(server, username)
    // Before multi-account support, the only bearer lived in the extensions' shared keychain.
    guard let stored = RememberedLogins.session(account) ?? Credentials.load(account.id) else {
      FinderLocation.update(nil)
      return
    }
    activeAccount = account
    guard let attempt = try? startAuthentication() else { return }
    do {
      try await activate(account, bearer: stored, attempt: attempt)
    } catch {
      guard !retired, authAttempt == attempt else { return }
      if (error as? ServiceError)?.status == 401 {
        reset(reason: "登入已到期，請重新登入。")
      } else {
        connectionIssue = error.localizedDescription
      }
    }
  }

  func accountFor(_ server: URL, _ username: String) -> NativeAccount {
    accounts.first { $0.server == server && $0.username == username }
      ?? NativeAccount(server: server, username: username)
  }

  private func startAuthentication() throws -> UUID {
    guard !retired else { throw CancellationError() }
    guard rotatingBearer == nil else {
      throw ServiceError(status: 409, message: "正在更新登入時段，請稍候。")
    }
    authAttempt = UUID()
    return authAttempt
  }

  private func checkAttempt(_ attempt: UUID) throws {
    try Task.checkCancellation()
    guard !retired, authAttempt == attempt else { throw CancellationError() }
  }

  func login(
    address: String, user: String, password: String, otp: String, newPassword: String? = nil,
    remember: Bool = false, offerAgain: Bool = false
  ) async throws {
    let server = try Self.serverURL(address)
    let account = accountFor(server, user)
    let attempt = try startAuthentication()
    let encoded =
      password.addingPercentEncoding(
        withAllowedCharacters: CharacterSet(
          charactersIn: "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-_.!~*'()"))
      ?? ""
    let data = try await exchange(
      newPassword == nil ? "auth/login" : "auth/password/change-required", server: server,
      method: "POST",
      query: ["username": user, "session": "native"],
      json: newPassword.map { ["password": $0, "passwordConfirm": $0] },
      headers: ["X-Password": encoded, "X-Secret": otp])
    guard let bearer = String(data: data, encoding: .utf8), !bearer.isEmpty else {
      throw URLError(.cannotParseResponse)
    }
    try await activate(
      account, bearer: bearer, attempt: attempt, passwordLogin: true, offerAgain: offerAgain,
      savedPassword: remember ? newPassword ?? password : nil)
  }

  func switchAccount(_ account: NativeAccount) async throws {
    let attempt = try startAuthentication()
    guard let stored = RememberedLogins.session(account) else {
      throw ServiceError(status: 401, message: "請重新登入此帳戶。")
    }
    do { try await activate(account, bearer: stored, attempt: attempt) } catch let error
      as ServiceError where error.status == 401
    {
      try checkAttempt(attempt)
      RememberedLogins.dropSession(account)
      throw error
    }
  }

  private func activate(
    _ account: NativeAccount, bearer: String, attempt: UUID, passwordLogin: Bool = false,
    offerAgain: Bool = false, savedPassword: String? = nil
  ) async throws {
    try checkAttempt(attempt)
    guard let deadline = SessionExpiry.date(in: bearer), deadline > Date() else {
      throw ServiceError(status: 401, message: "登入已到期，請重新登入。")
    }
    let response = try await exchange(
      "users", server: account.server, bearer: bearer, query: ["username": "self"])
    let user = try decoder.decode(Profile.self, from: response)
    guard user.username == account.username else {
      throw ServiceError(status: 403, message: "伺服器回傳的帳戶與所選帳戶不符。")
    }
    struct Capabilities: Decodable {
      struct Providers: Decodable { let nativeBiometric: Bool? }
      let authProviders: Providers?
    }
    let caps = try? await exchange("finder/capabilities", server: account.server, bearer: bearer)
    let supported =
      caps.flatMap { try? decoder.decode(Capabilities.self, from: $0) }?.authProviders?
      .nativeBiometric == true
    try checkAttempt(attempt)
    guard deadline > Date() else { throw ServiceError(status: 401, message: "登入已到期，請重新登入。") }
    try installVerified(
      account, bearer: bearer, deadline: deadline, user: user,
      fingerprint: NativeAccess.fingerprint(response),
      supported: supported, passwordLogin: passwordLogin, offerAgain: offerAgain,
      savedPassword: savedPassword)
  }

  private func installVerified(
    _ original: NativeAccount, bearer: String, deadline: Date, user: Profile, fingerprint: String,
    supported: Bool, passwordLogin: Bool = false, offerAgain: Bool = false,
    savedPassword: String? = nil
  ) throws {
    var account = original
    let newDomain = account.accessFingerprint != fingerprint
    account.accessFingerprint = fingerprint
    if let savedPassword {
      try RememberedLogins.save(
        server: account.server, username: account.username, password: savedPassword)
    }
    let previousBearer = RememberedLogins.session(account)
    try RememberedLogins.storeSession(bearer, for: account)
    do { try Credentials.save(bearer, account: account.id) } catch {
      if let previousBearer {
        try? RememberedLogins.storeSession(previousBearer, for: account)
      } else {
        RememberedLogins.dropSession(account)
      }
      throw error
    }
    let next: FinderClient
    if profile != nil, let host {
      next = FinderClient()
      next.host = host
      clearWorkspace()
      retired = true
      host.current = next
    } else {
      next = self
    }
    if let old = ProviderAccount.current, old.key != account.id { Credentials.remove(old.key) }
    if newDomain { FinderLocation.update(nil) }
    FinderLocation.update(.session(base: account.server, user: account.username))
    next.activeAccount = account
    next.base = account.server
    next.rememberAccount(account)
    next.sessionGeneration = UUID()
    next.token = bearer
    next.expiresAt = deadline
    next.scheduleExpiry(deadline)
    next.connectionIssue = nil
    next.signInNotice = nil
    next.nativeBiometricSupported = supported
    next.recentPasswordUntil = passwordLogin ? Date().addingTimeInterval(295) : nil
    next.profile = user
    Task { await next.refreshAvatar() }
    next.enrollmentOffer =
      passwordLogin && supported && account.credentialID == nil
      && (!account.offeredBiometrics || offerAgain) && NativeBiometrics.kind != nil
    UserDefaults.standard.set(account.server.absoluteString, forKey: "server")
    UserDefaults.standard.set(account.username, forKey: "account")
    if let previousBearer, previousBearer != bearer,
      SessionExpiry.date(in: previousBearer) ?? .distantPast > Date()
    {
      Task {
        _ = try? await next.exchange(
          "auth/logout", server: account.server, bearer: previousBearer, method: "POST")
      }
    }
  }

  func refreshAccess() async {
    if let accessCheck {
      await accessCheck.value
      return
    }
    guard !retired, let account = activeAccount, profile != nil, let bearer = token,
      let deadline = expiresAt,
      !expireIfNeeded()
    else { return }
    let generation = sessionGeneration
    let check = Task { @MainActor in
      defer { accessCheck = nil }
      do {
        let data = try await exchange(
          "users", server: account.server, bearer: bearer, query: ["username": "self"])
        guard !retired, generation == sessionGeneration, token == bearer, !expireIfNeeded() else {
          return
        }
        let user = try decoder.decode(Profile.self, from: data)
        guard user.username == account.username else {
          reset(reason: "帳戶身分已變更，請重新登入。")
          return
        }
        let fingerprint = try NativeAccess.fingerprint(data)
        guard fingerprint != activeAccount?.accessFingerprint else {
          // Another client can update this account's avatar while Finder is in the background.
          Task { await refreshAvatar() }
          return
        }
        // Use the latest local biometric state: enrollment may have completed during the GET.
        try installVerified(
          activeAccount ?? account, bearer: bearer, deadline: deadline, user: user,
          fingerprint: fingerprint, supported: nativeBiometricSupported)
      } catch {
        guard !retired, generation == sessionGeneration, token == bearer, rotatingBearer != bearer
        else { return }
        if let issue = error as? ServiceError, [401, 403].contains(issue.status) {
          reset(reason: "登入已失效，請重新登入。")
        } else {
          // Hide old materialized data until the server can validate access again. Keep
          // the private session so Retry can resume without asking for a password.
          Credentials.remove(account.id)
          FinderLocation.update(nil)
          clearWorkspace()
          if let host {
            let next = FinderClient()
            next.host = host
            next.connectionIssue = error.localizedDescription
            next.activeAccount = account
            retired = true
            host.current = next
          } else {
            connectionIssue = error.localizedDescription
          }
        }
      }
    }
    accessCheck = check
    await check.value
  }

  private func scheduleExpiry(_ deadline: Date) {
    expiryTask?.cancel()
    let generation = sessionGeneration
    expiryTask = Task { [weak self] in
      while deadline > Date() {
        do { try await Task.sleep(for: .seconds(max(0, deadline.timeIntervalSinceNow))) } catch {
          return
        }
      }
      guard let self, sessionGeneration == generation else { return }
      expireIfNeeded()
    }
  }

  @discardableResult func expireIfNeeded() -> Bool {
    guard let expiresAt, expiresAt <= Date() else { return false }
    reset(reason: "登入已到期，請重新登入。")
    return true
  }

  func showLoginPicker() {
    if let account = activeAccount, let stored = Credentials.load(account.id) {
      // A legacy installation can reach this screen before its first successful migration.
      do { try RememberedLogins.storeSession(stored, for: account) } catch {
        connectionIssue = error.localizedDescription
        return
      }
      Credentials.remove(account.id)
      rememberAccount(account)
    }
    FinderLocation.update(nil)
    clearWorkspace()
    UserDefaults.standard.removeObject(forKey: "account")
  }

  func logout() async throws {
    guard let account = activeAccount else { return }
    try await logout(account)
  }

  func logout(_ account: NativeAccount) async throws {
    let attempt = try startAuthentication()
    let stored =
      RememberedLogins.session(account) ?? (activeAccount?.id == account.id ? token : nil)
    if let stored, let deadline = SessionExpiry.date(in: stored), deadline > Date() {
      do {
        _ = try await exchange(
          "auth/logout", server: account.server, bearer: stored, method: "POST")
      } catch let error as ServiceError where error.status == 401
      { /* Server already revoked this session. */  }
    }
    try checkAttempt(attempt)
    if account.id == activeAccount?.id { reset() } else { RememberedLogins.dropSession(account) }
    // Also refresh inactive account rows whose session status is stored in the keychain.
    accounts = NativeAccount.saved()
  }

  private func clearWorkspace() {
    avatarRead?.cancel()
    avatarRead = nil
    avatarImage = nil
    avatarRevision = UUID()
    updatingAvatar = false
    thumbnails.removeAllObjects()
    try? FileManager.default.removeItem(at: previewRoot)
    for directory in exportDirectories { try? FileManager.default.removeItem(at: directory) }
    exportDirectories.removeAll()
    expiryTask?.cancel()
    expiryTask = nil
    sessionGeneration = UUID()
    authAttempt = UUID()
    profile = nil
    token = nil
    base = nil
    expiresAt = nil
    connectionIssue = nil
    enrollmentOffer = false
    renewedUntil = nil
    recentPasswordUntil = nil
    nativeBiometricSupported = false
    activeAccount = nil
  }

  func reset(reason: String? = nil) {
    guard !retired else { return }
    if let account = activeAccount {
      Credentials.remove(account.id)
      RememberedLogins.dropSession(account)
    }
    FinderLocation.update(nil)
    clearWorkspace()
    UserDefaults.standard.removeObject(forKey: "account")
    if let host {
      let login = FinderClient()
      login.host = host
      login.signInNotice = reason
      retired = true
      host.current = login
    } else {
      signInNotice = reason
    }
  }

  func send(
    _ route: String, method: String = "GET", query: [String: String] = [:],
    json: Any? = nil, bytes: Data? = nil, headers: [String: String] = [:]
  ) async throws -> Data {
    _ = expireIfNeeded()
    guard !retired, let base, let token else { throw URLError(.userAuthenticationRequired) }
    let generation = sessionGeneration
    do {
      let data = try await exchange(
        route, server: base, bearer: token, method: method, query: query,
        json: json, bytes: bytes, headers: headers)
      try checkGeneration(generation)
      return data
    } catch let error as ServiceError where error.status == 401 {
      try checkGeneration(generation)
      guard self.token == token, rotatingBearer != token else { throw error }
      if route.hasPrefix("finder/admin"),
        headers.keys.contains(where: { $0.caseInsensitiveCompare("X-Password") == .orderedSame })
      {
        do {
          _ = try await exchange("users", server: base, bearer: token, query: ["username": "self"])
        } catch let probe as ServiceError where probe.status == 401 {
          try checkGeneration(generation)
          if self.token == token && rotatingBearer != token { reset(reason: "登入已失效，請重新登入。") }
        } catch { /* A transport failure cannot confirm session revocation. */  }
      } else {
        reset(reason: "登入已失效，請重新登入。")
      }
      throw error
    }
  }

  private func checkGeneration(_ generation: UUID) throws {
    try Task.checkCancellation()
    guard !retired, generation == sessionGeneration else { throw CancellationError() }
  }

  func isMCPSession(_ account: NativeAccount, generation: UUID) -> Bool {
    !retired && generation == sessionGeneration && activeAccount?.id == account.id
      && base == account.server && profile?.username == account.username
      && (expiresAt ?? .distantPast) > Date()
  }

  func sendMCP(
    _ path: String, account: NativeAccount, generation: UUID, method: String = "GET",
    json: [String: Any]? = nil
  ) async throws -> Data {
    try checkGeneration(generation)
    guard isMCPSession(account, generation: generation) else { throw CancellationError() }
    let data = try await send(
      "finder/mcp/" + path, method: method, json: json,
      headers: try NativeMCPRequest.headers(for: account))
    guard isMCPSession(account, generation: generation) else { throw CancellationError() }
    return data
  }

  private func exchange(
    _ route: String, server: URL, bearer: String? = nil, method: String = "GET",
    query: [String: String] = [:], json: Any? = nil, bytes: Data? = nil,
    headers: [String: String] = [:]
  ) async throws -> Data {
    var req = try makeRequest(route, server: server, bearer: bearer, query: query)
    req.httpMethod = method
    for (name, value) in headers { req.setValue(value, forHTTPHeaderField: name) }
    if let json {
      req.httpBody = try JSONSerialization.data(withJSONObject: json)
      req.setValue("application/json", forHTTPHeaderField: "Content-Type")
    } else {
      req.httpBody = bytes
    }
    let (data, response) = try await session.data(for: req)
    try validate(data, response)
    return data
  }

  private func request(_ route: String, query: [String: String]) throws -> URLRequest {
    _ = expireIfNeeded()
    guard !retired, let base, let token else { throw URLError(.userAuthenticationRequired) }
    return try makeRequest(route, server: base, bearer: token, query: query)
  }

  private func makeRequest(_ route: String, server: URL, bearer: String?, query: [String: String])
    throws -> URLRequest
  {
    guard
      var parts = URLComponents(
        url: server.appending(path: "api").appending(path: route), resolvingAgainstBaseURL: false)
    else { throw URLError(.badURL) }
    if !query.isEmpty {
      parts.queryItems = query.map { URLQueryItem(name: $0.key, value: $0.value) }
      // Finder parses a literal + as a space, including in archive names and source paths.
      parts.percentEncodedQuery = parts.percentEncodedQuery?.replacingOccurrences(of: "+", with: "%2B")
    }
    guard let url = parts.url else { throw URLError(.badURL) }
    var req = URLRequest(url: url, cachePolicy: .reloadIgnoringLocalCacheData)
    if let bearer { req.setValue("Bearer " + bearer, forHTTPHeaderField: "Authorization") }
    return req
  }

  private func validate(_ data: Data, _ response: URLResponse) throws {
    guard let http = response as? HTTPURLResponse else { throw URLError(.badServerResponse) }
    let envelope = (try? JSONSerialization.jsonObject(with: data)) as? [String: Any]
    let failures = envelope?["failed"] as? [[String: Any]]
    if !(200..<300).contains(http.statusCode) || !(failures ?? []).isEmpty {
      let message =
        (envelope?["message"] as? String) ?? (failures?.first?["message"] as? String)
        ?? "伺服器回應 \(http.statusCode)。"
      throw ServiceError(status: http.statusCode, message: message)
    }
  }

  func entries(source: String, path: String) async throws -> [Entry] {
    let listing = try decoder.decode(
      Listing.self,
      from: await send(
        "resources",
        query: ["source": source, "path": path, "viewTokens": "false", "skipExtendedAttrs": "true"])
    )
    return (listing.folders ?? []).sorted(by: nameOrder)
      + (listing.files ?? []).sorted(by: nameOrder)
  }

  func trash() async throws -> [Removed] {
    var result: [Removed] = []
    var cursor = ""
    repeat {
      let page = try decoder.decode(
        TrashPage.self, from: await send("trash", query: cursor.isEmpty ? [:] : ["cursor": cursor]))
      result += page.items
      cursor = page.nextCursor ?? ""
    } while !cursor.isEmpty
    return result
  }

  private func nameOrder(_ a: Entry, _ b: Entry) -> Bool {
    a.name.localizedStandardCompare(b.name) == .orderedAscending
  }
}

extension FinderClient {
  func contents(_ folder: FolderAddress) async throws -> [FinderItem] {
    try await entries(source: folder.source, path: folder.path).map {
      FinderItem(address: folder.child($0.name), entry: $0)
    }
  }
  func library() async throws -> [FinderMark] {
    try decoder.decode([FinderMark].self, from: await send("finder/library"))
  }
  func editMark(_ item: FinderItem, field: String, enabled: Bool = true, tag: String = "")
    async throws
  {
    _ = try await send(
      "finder/library", method: "PATCH",
      json: [
        "source": item.address.source, "path": item.address.path, "field": field,
        "enabled": enabled, "tag": tag,
      ])
  }
  func search(_ text: String, sources: [String], in folder: FolderAddress? = nil) async throws
    -> [FinderItem]
  {
    struct Hit: Decodable {
      let source: String, path: String
      var type: String?
      var size: Int64?
      var modified: String?
    }
    var params = ["terms": text, "limit": folder == nil ? "500" : "1000"]
    if let folder {
      params["scope"] = folder.source + ":" + folder.path
    } else {
      params["sources"] = sources.joined(separator: ",")
    }
    let bytes = try await send(
      "tools/search", query: params,
      headers: ["SessionId": UUID().uuidString])
    return try (decoder.decode([Hit]?.self, from: bytes) ?? []).map { h in
      let relative = h.path.split(separator: "/").joined(separator: "/")
      let address = FolderAddress(source: h.source, path: joined(folder?.path ?? "/", relative))
      return FinderItem(
        address: address,
        entry: Entry(
          name: address.name, type: h.type ?? "application/octet-stream", size: h.size ?? 0,
          modified: h.modified))
    }
  }
  func previewRequest(_ item: FinderItem, media: Bool = false) async throws -> URLRequest {
    let generation = sessionGeneration
    struct Grant: Decodable { let viewToken: String }
    let grant = try decoder.decode(
      Grant.self,
      from: await send(
        "resources/view-token", method: "POST", query: ["source": item.address.source]))
    try checkGeneration(generation)
    return try request(
      media ? "media/stream" : "resources/view",
      query: [
        "source": item.address.source, "file": item.address.path, "viewToken": grant.viewToken,
      ])
  }
  func mediaAsset(_ item: FinderItem) async throws -> AVURLAsset {
    let generation = sessionGeneration
    let req = try await previewRequest(item, media: true)
    try checkGeneration(generation)
    guard let url = req.url, let base, let token,
      let cookie = mediaCookie(base: base, token: token)
    else { throw URLError(.userAuthenticationRequired) }
    return AVURLAsset(url: url, options: [AVURLAssetHTTPCookiesKey: [cookie]])
  }
  private func mediaCookie(base: URL, token: String) -> HTTPCookie? {
    guard let host = base.host else { return nil }
    var fields: [HTTPCookiePropertyKey: Any] = [
      .name: "filebrowser_quantum_jwt", .value: token, .domain: host,
      .path: base.path.isEmpty ? "/" : base.path,
    ]
    if base.scheme == "https" { fields[.secure] = "TRUE" }
    return HTTPCookie(properties: fields)
  }
  func previewText(_ item: FinderItem) async throws -> (String, Bool) {
    let generation = sessionGeneration
    let limit = 128 * 1024
    var req = try await previewRequest(item)
    if item.entry.size > 0 { req.setValue("bytes=0-\(limit)", forHTTPHeaderField: "Range") }
    let (stream, response) = try await session.bytes(for: req)
    try validate(Data(), response)
    var bytes = Data()
    for try await byte in stream {
      bytes.append(byte)
      if bytes.count > limit { break }
    }
    try checkGeneration(generation)
    let cut = bytes.count > limit || item.entry.size > limit
    let prefix = bytes.prefix(limit)
    if prefix.starts(with: [0xff, 0xfe]) || prefix.starts(with: [0xfe, 0xff]) {
      return (String(data: prefix, encoding: .utf16) ?? "", cut)
    }
    return (String(decoding: prefix, as: UTF8.self), cut)
  }
  func temporaryFile(
    _ item: FinderItem, forExport: Bool = false, in batch: URL? = nil,
    named exportName: String? = nil
  ) async throws -> URL {
    let generation = sessionGeneration
    var req: URLRequest
    if forExport {
      guard
        profile?.scopes?.first(where: { $0.name == item.address.source })?.permissions.download
          == true
      else { throw URLError(.noPermissionsToReadFile) }
      req = try request(
        "resources/download", query: ["source": item.address.source, "file": item.address.path])
    } else {
      req = try await previewRequest(item)
    }
    let (file, response) = try await session.download(for: req)
    defer { try? FileManager.default.removeItem(at: file) }
    try validate(Data(), response)
    try checkGeneration(generation)
    let directory =
      batch
      ?? previewRoot.appending(path: UUID().uuidString, directoryHint: .isDirectory)
    let name = exportName ?? (item.name as NSString).lastPathComponent
    guard ExportNames.valid(name) else { throw URLError(.badURL) }
    let target = directory.appendingPathComponent(name)
    try FileManager.default.createDirectory(
      at: directory, withIntermediateDirectories: true,
      attributes: [.protectionKey: FileProtectionType.completeUntilFirstUserAuthentication])
    do { try FileManager.default.moveItem(at: file, to: target) } catch {
      try? FileManager.default.removeItem(at: directory)
      throw error
    }
    if batch != nil { exportDirectories.insert(directory) }
    return target
  }

}

struct FinderDisk: Decodable {
  struct Quota: Decodable { let limitBytes: Int64, usedBytes: Int64, reservedBytes: Int64 }
  let readOnly: Bool?
  let totalRoot: Int64?, usedAltRoot: Int64?, scopeQuota: Quota?
  var available: Int64? {
    let pool = totalRoot.flatMap { total in
      usedAltRoot.flatMap { total > 0 ? max(0, total - $0) : nil }
    }
    if let q = scopeQuota, q.limitBytes > 0 {
      let quota = max(0, q.limitBytes - q.usedBytes - q.reservedBytes)
      return min(pool ?? quota, quota)
    }
    return pool
  }
}
extension FinderClient {
  func diskInfo() async throws -> [String: FinderDisk] {
    try decoder.decode([String: FinderDisk].self, from: await send("settings/sources"))
  }
  func thumbnail(_ item: FinderItem) async throws -> UIImage? {
    let generation = sessionGeneration
    let cacheKey =
      [item.address.source, item.address.path, item.entry.modified ?? "", String(item.entry.size)]
      .joined(separator: "\u{0}") as NSString
    if let image = thumbnails.object(forKey: cacheKey) { return image }
    let req: URLRequest
    if item.entry.hasPreview == true {
      req = try request(
        "resources/preview",
        query: ["source": item.address.source, "path": item.address.path, "size": "small"])
    } else if item.entry.size > 0 && item.entry.size <= 512 * 1024 {
      req = try await previewRequest(item)
    } else {
      return nil
    }
    let (data, response) = try await session.data(for: req)
    guard let http = response as? HTTPURLResponse, (200..<300).contains(http.statusCode) else {
      return nil
    }
    let cg = await Task.detached(priority: .utility) {
      guard let source = CGImageSourceCreateWithData(data as CFData, nil) else {
        return Optional<CGImage>.none
      }
      return CGImageSourceCreateThumbnailAtIndex(
        source, 0,
        [
          kCGImageSourceCreateThumbnailFromImageAlways: true,
          kCGImageSourceCreateThumbnailWithTransform: true,
          kCGImageSourceThumbnailMaxPixelSize: 192,
        ] as CFDictionary)
    }.value
    try checkGeneration(generation)
    guard let cg else { return nil }
    let image = UIImage(cgImage: cg)
    thumbnails.setObject(image, forKey: cacheKey, cost: cg.bytesPerRow * cg.height)
    return image
  }
}

extension FinderClient {
  private struct NativeChallenge: Decodable { let sessionID, challenge: String }

  func acknowledgeOffer() {
    enrollmentOffer = false
    guard var account = activeAccount else { return }
    account.offeredBiometrics = true
    rememberAccount(account)
  }

  func enableBiometrics() async throws {
    guard var account = activeAccount, let token, nativeBiometricSupported,
      account.credentialID == nil
    else {
      throw ServiceError(status: 403, message: "此帳戶暫時無法啟用生物認證。")
    }
    let attempt = try startAuthentication()
    let tag = UUID().uuidString
    var registered = false
    defer { if !registered { NativeBiometrics.remove(tag) } }
    let publicKey = try NativeBiometrics.publicKey(tag: tag)
    let bytes = try await exchange(
      "auth/native/begin-register", server: account.server, bearer: token,
      method: "POST", json: ["publicKey": publicKey])
    let challenge = try decoder.decode(NativeChallenge.self, from: bytes)
    try checkAttempt(attempt)
    let signature = try await NativeBiometrics.sign(challenge.challenge, tag: tag, account: account)
    try checkAttempt(attempt)
    struct Registration: Decodable { let credentialID: String }
    let result = try await exchange(
      "auth/native/finish-register", server: account.server, bearer: token,
      method: "POST", json: ["sessionID": challenge.sessionID, "signature": signature])
    let credential = try decoder.decode(Registration.self, from: result)
    do { try checkAttempt(attempt) } catch {
      _ = try? await exchange(
        "auth/native/credentials/" + credential.credentialID, server: account.server,
        bearer: token, method: "DELETE")
      throw error
    }
    account.offeredBiometrics = true
    account.keyTag = tag
    account.credentialID = credential.credentialID
    rememberAccount(account)
    registered = true
  }

  func disableBiometrics() async throws {
    guard var account = activeAccount, let credential = account.credentialID else { return }
    do { _ = try await send("auth/native/credentials/" + credential, method: "DELETE") } catch let
      error as ServiceError where error.status == 404
    { /* Already removed on the server. */  }
    if let tag = account.keyTag { NativeBiometrics.remove(tag) }
    account.keyTag = nil
    account.credentialID = nil
    account.offeredBiometrics = true
    rememberAccount(account)
  }

  func biometricLogin(_ account: NativeAccount, renewCurrent: Bool = false) async throws {
    if renewCurrent, profile == nil || activeAccount?.id != account.id {
      throw ServiceError(status: 401, message: "請重新選擇要驗證的帳戶。")
    }
    guard let credential = account.credentialID, let tag = account.keyTag else {
      throw ServiceError(status: 401, message: "請使用密碼登入。")
    }
    let attempt = try startAuthentication()
    let currentBearer = renewCurrent ? token : nil
    let query = renewCurrent ? ["reauth": "current"] : [:]
    let bytes = try await exchange(
      "auth/native/begin-login", server: account.server, bearer: currentBearer, method: "POST",
      query: query,
      json: ["username": account.username, "credentialID": credential])
    let challenge = try decoder.decode(NativeChallenge.self, from: bytes)
    try checkAttempt(attempt)
    let signature = try await NativeBiometrics.sign(challenge.challenge, tag: tag, account: account)
    try checkAttempt(attempt)
    // The server revokes the old bearer in finish-login. An in-flight request may
    // receive its 401 just before this task receives the replacement.
    rotatingBearer = currentBearer
    defer { if rotatingBearer == currentBearer { rotatingBearer = nil } }
    let data = try await exchange(
      "auth/native/finish-login", server: account.server, bearer: currentBearer,
      method: "POST", query: query,
      json: ["sessionID": challenge.sessionID, "signature": signature])
    guard let bearer = String(data: data, encoding: .utf8) else {
      throw URLError(.cannotParseResponse)
    }
    if renewCurrent {
      try checkAttempt(attempt)
      guard let deadline = SessionExpiry.date(in: bearer), deadline > Date() else {
        throw URLError(.cannotParseResponse)
      }
      // Persist the server-committed rotation before any further network operation.
      try RememberedLogins.storeSession(bearer, for: account)
      try Credentials.save(bearer, account: account.id)
      token = bearer
      expiresAt = deadline
      recentPasswordUntil = nil
      scheduleExpiry(deadline)
      renewedUntil = deadline
    } else {
      try await activate(account, bearer: bearer, attempt: attempt)
    }
  }
}

extension FinderClient {
  private func avatarHeaders(for account: NativeAccount) throws -> [String: String] {
    let unreserved = CharacterSet(
      charactersIn: "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-._~")
    guard activeAccount?.id == account.id, profile?.username == account.username,
      let encoded = account.username.addingPercentEncoding(withAllowedCharacters: unreserved)
    else { throw CancellationError() }
    return ["X-Finder-Username": encoded]
  }

  func refreshAvatar() async {
    guard !updatingAvatar, let account = activeAccount, profile != nil else { return }
    if let avatarRead { await avatarRead.value; return }
    let revision = UUID()
    avatarRevision = revision
    // The toolbar and Accounts share this read even if the sheet dismisses mid-request.
    let read = Task { @MainActor in
      defer { if avatarRevision == revision { avatarRead = nil } }
      try? await readAvatar(account, revision: revision)
    }
    avatarRead = read
    await read.value
  }

  private func readAvatar(_ account: NativeAccount, revision: UUID) async throws {
    let data = try await send("finder/avatar", headers: avatarHeaders(for: account))
    guard avatarRevision == revision, activeAccount?.id == account.id else { return }
    if data.isEmpty {
      avatarImage = nil
    } else {
      guard let image = UIImage(data: data) else { throw URLError(.cannotDecodeContentData) }
      avatarImage = image
    }
  }

  func updateAvatar(_ png: Data?, account: NativeAccount, generation: UUID) async throws {
    try checkGeneration(generation)
    var headers = try avatarHeaders(for: account)
    guard !updatingAvatar else { throw ServiceError(status: 409, message: "正在更新頭像，請稍候。") }
    if png != nil { headers["Content-Type"] = "image/png" }
    avatarRead?.cancel()
    avatarRead = nil
    let revision = UUID()
    avatarRevision = revision
    updatingAvatar = true
    defer { if avatarRevision == revision { updatingAvatar = false } }
    _ = try await send(
      "finder/avatar", method: png == nil ? "DELETE" : "PUT", bytes: png, headers: headers)
    try checkGeneration(generation)
    avatarImage = nil
    if png != nil { try await readAvatar(account, revision: revision) }
  }
}
