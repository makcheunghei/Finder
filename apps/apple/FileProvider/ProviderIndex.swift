import CryptoKit
import FileProvider
import Foundation
import UniformTypeIdentifiers

struct ProviderRecord: Codable, Equatable {
  let id: String, parent: String, source: String, path: String, entry: Entry, rights: FileRights
  var sealed: Bool? = nil
  var canWrite: Bool {
    if entry.isFolder { return rights.create == true }
    return rights.download == true && rights.create == true && rights.modify == true
      && rights.delete == true
  }
  var needsReadOnlyMetadata: Bool { !source.isEmpty && !canWrite && sealed != true }
  var remote: RemoteFolder { .init(source: source, path: path) }
  static var root: Self {
    let id = NSFileProviderItemIdentifier.rootContainer.rawValue
    return .init(
      id: id, parent: id, source: "", path: "/",
      entry: .init(name: "Finder", type: "directory", size: 0, modified: nil),
      rights: .init(view: true, create: false, modify: false, delete: false, download: false))
  }
}

final class ProviderFile: NSObject, NSFileProviderItem {
  let record: ProviderRecord
  init(_ record: ProviderRecord) { self.record = record }
  var itemIdentifier: NSFileProviderItemIdentifier { .init(record.id) }
  var parentItemIdentifier: NSFileProviderItemIdentifier { .init(record.parent) }
  var filename: String { record.entry.name }
  var contentType: UTType {
    record.entry.isFolder
      ? .folder : UTType(filenameExtension: (filename as NSString).pathExtension) ?? .data
  }
  var capabilities: NSFileProviderItemCapabilities {
    if record.entry.isFolder {
      var caps: NSFileProviderItemCapabilities = [.allowsContentEnumerating, .allowsEvicting]
      if !record.source.isEmpty && (record.canWrite || record.sealed != true) {
        caps.insert(.allowsAddingSubItems)
      }
      return caps
    }
    var caps: NSFileProviderItemCapabilities = [.allowsEvicting]
    if record.canWrite || record.sealed != true { caps.insert(.allowsWriting) }
    if record.rights.download == true { caps.insert(.allowsReading) }
    return caps
  }
  var fileSystemFlags: NSFileProviderFileSystemFlags {
    var flags: NSFileProviderFileSystemFlags = []
    if record.entry.isFolder || record.rights.download == true { flags.insert(.userReadable) }
    if record.canWrite { flags.insert(.userWritable) }
    if record.entry.isFolder { flags.insert(.userExecutable) }
    return flags
  }
  var documentSize: NSNumber? { record.entry.isFolder ? nil : NSNumber(value: record.entry.size) }
  private func date(_ raw: String?) -> Date? {
    guard let raw else { return nil }
    return (try? Date(raw, strategy: .iso8601.time(includingFractionalSeconds: true)))
      ?? (try? Date(raw, strategy: .iso8601))
  }
  var creationDate: Date? { date(record.entry.created) }
  var contentModificationDate: Date? { date(record.entry.modified) }
  static func contentVersion(_ entry: Entry) -> Data {
    Data("\(entry.size)|\(entry.modified ?? "")".utf8)
  }
  var itemVersion: NSFileProviderItemVersion {

    let metadata = "2|\(record.parent)|\(filename)|\(capabilities.rawValue)|\(record.entry.type)"
    return .init(
      contentVersion: Self.contentVersion(record.entry), metadataVersion: Data(metadata.utf8))
  }
}

actor ProviderIndex {
  private struct Change: Codable {
    let number: Int, parent: String, id: String, deleted: Bool
  }
  private struct Cache: Codable {
    var generation = 0
    var epoch = UUID().uuidString
    var folders = Set<String>()
    var records: [String: ProviderRecord] = [:]
    var changes: [Change] = []
    var oldestAnchor = 0
  }
  private let accountID: NSFileProviderDomainIdentifier
  private let key: SymmetricKey
  private let file: URL
  private var cache: Cache
  private var pendingMetadata = Set<String>()
  private var finishingMetadata = false
  private var loading: [String: Task<[ProviderRecord], Error>] = [:]
  init(account: ProviderAccount) throws {
    let encryptionKey = SymmetricKey(data: account.indexKey)
    let directory = try FileManager.default.url(
      for: .applicationSupportDirectory, in: .userDomainMask, appropriateFor: nil, create: true)
    let indexes = directory.appendingPathComponent("WebFinderIndexes", isDirectory: true)
    try FileManager.default.createDirectory(at: indexes, withIntermediateDirectories: true)
    let indexFile = indexes.appendingPathComponent(account.identifier.rawValue + ".index")
    for retired in try FileManager.default.contentsOfDirectory(
      at: indexes, includingPropertiesForKeys: nil)
    where retired.pathExtension == "index" && retired != indexFile {
      try FileManager.default.removeItem(at: retired)
    }
    if FileManager.default.fileExists(atPath: indexFile.path) {
      let box = try AES.GCM.SealedBox(combined: Data(contentsOf: indexFile))
      cache = try JSONDecoder().decode(Cache.self, from: AES.GCM.open(box, using: encryptionKey))
    } else {
      cache = Cache()
    }
    accountID = account.identifier
    key = encryptionKey
    file = indexFile
  }
  func record(_ id: String) throws -> ProviderRecord {
    if id == ProviderRecord.root.id { return .root }
    if id == NSFileProviderItemIdentifier.trashContainer.rawValue {
      return .init(
        id: id, parent: ProviderRecord.root.id, source: "", path: "/",
        entry: .init(name: ".Trash", type: "directory", size: 0, modified: nil),
        rights: ProviderRecord.root.rights)
    }
    guard let record = cache.records[id] else {
      throw NSError.fileProviderErrorForNonExistentItem(withIdentifier: .init(id))
    }
    return record
  }
  func anchor() -> NSFileProviderSyncAnchor {
    .init(Data("\(cache.epoch):\(cache.generation)".utf8))
  }
  private func children(_ parent: String) -> [ProviderRecord] {
    cache.records.values.filter { $0.parent == parent }
  }
  private func replace(_ parent: String, _ next: [ProviderRecord]) throws {
    var updated = cache
    let before = children(parent)
    let current = Set(next.map(\.id))
    var removed = before.filter { !current.contains($0.id) }
    let changed = next.filter { updated.records[$0.id] != $0 }
    let first = updated.folders.insert(parent).inserted
    guard first || !removed.isEmpty || !changed.isEmpty else { return }
    updated.generation += 1
    while let item = removed.popLast() {
      if item.entry.isFolder { removed += updated.records.values.filter { $0.parent == item.id } }
      updated.folders.remove(item.id)
      updated.records.removeValue(forKey: item.id)
      updated.changes.append(
        .init(number: updated.generation, parent: item.parent, id: item.id, deleted: true))
    }
    for item in changed {
      updated.records[item.id] = item
      updated.changes.append(
        .init(number: updated.generation, parent: parent, id: item.id, deleted: false))
    }
    if updated.changes.count > 12000 {
      let cutoff = updated.changes[updated.changes.count - 8000].number
      updated.oldestAnchor = cutoff
      updated.changes.removeAll { $0.number <= cutoff }
    }
    guard ProviderAccount.current?.identifier == accountID else {
      throw NSFileProviderError(.notAuthenticated)
    }
    guard let bytes = try AES.GCM.seal(JSONEncoder().encode(updated), using: key).combined else {
      throw CocoaError(.fileWriteUnknown)
    }
    try bytes.write(to: file, options: [.atomic, .completeFileProtection])
    cache = updated
  }
  func refresh(_ parent: String, service: SystemFileService, afterWrite: Bool = false) async throws
    -> [ProviderRecord]
  {
    if let loading = loading[parent] {
      if !afterWrite { return try await loading.value }
      _ = try? await loading.value
      return try await refresh(parent, service: service)
    }
    let task = Task { () throws -> [ProviderRecord] in
      defer { loading.removeValue(forKey: parent) }
      return try await fetchFolder(parent, service: service)
    }
    loading[parent] = task
    return try await task.value
  }
  private func fetchFolder(_ parent: String, service: SystemFileService) async throws
    -> [ProviderRecord]
  {
    let container = try record(parent)
    let input: [(Entry, FileRights, RemoteFolder)]
    if parent == ProviderRecord.root.id {
      input = try await service.scopes().map { scope in
        (
          .init(name: scope.name, type: "directory", size: 0, modified: nil), scope.permissions,
          .init(source: scope.name, path: "/")
        )
      }
    } else {
      input = try await service.list(container.remote).filter { ExportNames.valid($0.name) }.map {
        ($0, container.rights, container.remote.child($0.name))
      }
    }
    _ = try record(parent)
    let old = Dictionary(uniqueKeysWithValues: children(parent).map { ($0.entry.name, $0) })
    let next = input.map { entry, rights, location in
      let existing = old[entry.name]
      let id = existing?.entry.isFolder == entry.isFolder ? existing?.id : nil
      return ProviderRecord(
        id: id ?? UUID().uuidString, parent: parent, source: location.source, path: location.path,
        entry: entry, rights: rights, sealed: existing?.sealed)
    }
    try replace(parent, next)
    return next
  }
  // Files creates a dataless replica first. Marking it immutable in the same filesystem
  // operation can fail with EPERM. Apply read-only capabilities after the system has
  // installed the replica. POSIX permissions and every server operation enforce access throughout.
  func didPublish(_ records: [ProviderRecord], manager: NSFileProviderManager) {
    pendingMetadata.formUnion(records.filter(\.needsReadOnlyMetadata).map(\.id))
    guard !finishingMetadata, !pendingMetadata.isEmpty else { return }
    finishingMetadata = true
    Task {
      defer { finishingMetadata = false }
      while !pendingMetadata.isEmpty {
        let ids = pendingMetadata
        pendingMetadata.removeAll()
        do {
          try await manager.waitForStabilization()
          let parents = try finishReadOnlyMetadata(ids)
          if !parents.isEmpty { try await manager.signalEnumerator(for: .workingSet) }
        } catch { return }
      }
    }
  }
  private func finishReadOnlyMetadata(_ ids: Set<String>) throws -> Set<String> {
    let parents = Set(
      ids.compactMap { cache.records[$0] }.filter(\.needsReadOnlyMetadata).map(\.parent))
    for parent in parents {
      let updated = children(parent).map { child in
        var item = child
        if ids.contains(item.id) { item.sealed = true }
        return item
      }
      try replace(parent, updated)
    }
    return parents
  }
  func items(_ id: String, service: SystemFileService) async throws -> [ProviderRecord] {
    if id == NSFileProviderItemIdentifier.trashContainer.rawValue { return [] }
    guard id == NSFileProviderItemIdentifier.workingSet.rawValue else {
      return try await refresh(id, service: service)
    }
    _ = try await refresh(ProviderRecord.root.id, service: service)
    let known = cache.folders.compactMap { cache.records[$0] }.sorted {
      $0.path.count < $1.path.count
    }
    for directory in known where cache.records[directory.id] != nil {
      do { _ = try await refresh(directory.id, service: service) } catch let error as ServiceError
        where [403, 404].contains(error.status)
      { try replace(directory.id, []) }
    }
    return Array(cache.records.values)
  }
  // The system keeps an enumerator for each presented folder or document. Replicated
  // providers deliver remote changes to those views through the working set.
  func observeFolder(_ parent: String, service: SystemFileService, manager: NSFileProviderManager)
    async
  {
    var generation = cache.generation
    var delay = 4
    while !Task.isCancelled {
      do {
        try await Task.sleep(for: .seconds(delay))
        try service.checkAccount()
        _ = try await refresh(parent, service: service)
        try Task.checkCancellation()
        let latest = cache.generation
        if generation < cache.oldestAnchor
          || (latest != generation
            && cache.changes.contains { $0.number > generation && $0.parent == parent })
        {
          try await manager.signalEnumerator(for: .workingSet)
        }
        generation = latest
        delay = 4
      } catch let error as ServiceError where [401, 403, 404].contains(error.status) {
        // The folder or its scope may have disappeared. Reconcile its parent and the domain.
        if !Task.isCancelled { try? await manager.signalEnumerator(for: .workingSet) }
        return
      } catch {
        if Task.isCancelled || (try? service.checkAccount()) == nil { return }
        delay = min(delay * 2, 60)
      }
    }
  }
  func changes(_ id: String, from old: NSFileProviderSyncAnchor, service: SystemFileService)
    async throws -> (
      items: [ProviderRecord], removed: [NSFileProviderItemIdentifier],
      anchor: NSFileProviderSyncAnchor
    )
  {
    let parts = String(decoding: old.rawValue, as: UTF8.self).split(separator: ":")
    guard parts.count == 2, parts[0] == cache.epoch, let number = Int(parts[1]),
      number >= cache.oldestAnchor, number <= cache.generation
    else {
      throw NSFileProviderError(.syncAnchorExpired)
    }
    _ = try await items(id, service: service)
    guard number >= cache.oldestAnchor else { throw NSFileProviderError(.syncAnchorExpired) }
    let events = cache.changes.filter {
      $0.number > number
        && ($0.parent == id || id == NSFileProviderItemIdentifier.workingSet.rawValue)
    }
    let ids = Set(events.map(\.id))
    return (
      ids.compactMap { cache.records[$0] },
      ids.filter { cache.records[$0] == nil }.map { .init($0) }, anchor()
    )
  }
}

private let registry = ProviderRegistry()
private final class ProviderRegistry: @unchecked Sendable {
  let lock = NSLock()
  var indexes: [NSFileProviderDomainIdentifier: ProviderIndex] = [:]
  func index(_ account: ProviderAccount) throws -> ProviderIndex {
    let domain = account.identifier
    lock.lock()
    defer { lock.unlock() }
    if let index = indexes[domain] { return index }
    let index = try ProviderIndex(account: account)
    indexes.removeAll()
    indexes[domain] = index
    return index
  }
}
func providerIndex(_ account: ProviderAccount) throws -> ProviderIndex {
  try registry.index(account)
}
