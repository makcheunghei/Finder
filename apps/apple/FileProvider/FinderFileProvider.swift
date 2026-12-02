import FileProvider
import Foundation
import UniformTypeIdentifiers

private func filesError(_ error: Error) -> Error {
  if error is CancellationError { return CocoaError(.userCancelled) }
  if let err = error as? ServiceError {
    switch err.status {
    case 401: return NSFileProviderError(.notAuthenticated)
    case 403: return CocoaError(.fileWriteNoPermission)
    case 404: return NSFileProviderError(.noSuchItem)
    case 409: return NSFileProviderError(.filenameCollision)
    case 507: return NSFileProviderError(.insufficientQuota)
    case 500...599: return NSFileProviderError(.serverUnreachable)
    default: return err
    }
  }
  if let err = error as? URLError {
    return err.code == .cancelled
      ? CocoaError(.userCancelled) as Error : NSFileProviderError(.serverUnreachable)
  }
  return error
}

private struct ProviderContext {
  let index: ProviderIndex, service: SystemFileService
  let manager: NSFileProviderManager
  init(_ domain: NSFileProviderDomain) throws {
    guard let account = ProviderAccount.current, account.identifier == domain.identifier else {
      throw NSFileProviderError(.notAuthenticated)
    }
    guard let manager = NSFileProviderManager(for: domain) else {
      throw NSFileProviderError(.providerNotFound)
    }
    self.manager = manager
    service = SystemFileService(account)
    try service.checkAccount()
    index = try providerIndex(account)
  }
}

final class FinderFileProvider: NSObject, NSFileProviderReplicatedExtension {
  let domain: NSFileProviderDomain
  private let observations = FolderObservations()
  required init(domain: NSFileProviderDomain) {
    self.domain = domain
    super.init()
  }
  func invalidate() { observations.invalidate() }
  private func perform<T>(
    _ operation: @escaping (ProviderContext, Progress) async throws -> T,
    completion: @escaping (Result<T, Error>) -> Void
  ) -> Progress {
    let progress = Progress(totalUnitCount: 1)
    let task = Task {
      do {
        try Task.checkCancellation()
        let context = try ProviderContext(domain)
        let result = try await operation(context, progress)
        try context.service.checkAccount()
        progress.completedUnitCount = progress.totalUnitCount
        completion(.success(result))
      } catch { completion(.failure(filesError(error))) }
      progress.cancellationHandler = nil
    }
    progress.cancellationHandler = { task.cancel() }
    return progress
  }
  func item(
    for identifier: NSFileProviderItemIdentifier, request: NSFileProviderRequest,
    completionHandler: @escaping (NSFileProviderItem?, Error?) -> Void
  ) -> Progress {
    perform({ context, _ in ProviderFile(try await context.index.record(identifier.rawValue)) }) {
      switch $0 {
      case .success(let item): completionHandler(item, nil)
      case .failure(let error): completionHandler(nil, error)
      }
    }
  }
  func fetchContents(
    for itemIdentifier: NSFileProviderItemIdentifier,
    version requestedVersion: NSFileProviderItemVersion?, request: NSFileProviderRequest,
    completionHandler: @escaping (URL?, NSFileProviderItem?, Error?) -> Void
  ) -> Progress {
    perform({ context, _ -> (URL, ProviderFile) in
      let record = try await context.index.record(itemIdentifier.rawValue)
      guard record.rights.download == true, !record.entry.isFolder else {
        throw CocoaError(.fileReadNoPermission)
      }
      guard let manager = NSFileProviderManager(for: self.domain) else {
        throw NSFileProviderError(.providerNotFound)
      }
      let local = try await context.service.download(
        record.remote, to: manager.temporaryDirectoryURL())
      do {
        let siblings = try await context.index.refresh(record.parent, service: context.service)
        guard let live = siblings.first(where: { $0.id == record.id }) else {
          throw NSFileProviderError(.noSuchItem)
        }
        let item = ProviderFile(live)
        guard item.itemVersion.contentVersion == ProviderFile(record).itemVersion.contentVersion,
          requestedVersion.map({ $0.contentVersion == item.itemVersion.contentVersion }) ?? true
        else { throw CocoaError(.fileReadUnknown) }
        try context.service.checkAccount()
        return (local, item)
      } catch {
        try? FileManager.default.removeItem(at: local)
        throw error
      }
    }) {
      switch $0 {
      case .success(let pair): completionHandler(pair.0, pair.1, nil)
      case .failure(let error): completionHandler(nil, nil, error)
      }
    }
  }
  func createItem(
    basedOn itemTemplate: NSFileProviderItem, fields: NSFileProviderItemFields, contents url: URL?,
    options: NSFileProviderCreateItemOptions, request: NSFileProviderRequest,
    completionHandler:
      @escaping (NSFileProviderItem?, NSFileProviderItemFields, Bool, Error?) -> Void
  ) -> Progress {
    perform({ context, progress -> ProviderFile in
      let parent = try await context.index.record(itemTemplate.parentItemIdentifier.rawValue)
      guard parent.entry.isFolder, parent.rights.create == true, !parent.source.isEmpty,
        ExportNames.valid(itemTemplate.filename)
      else { throw CocoaError(.fileWriteNoPermission) }
      let target = parent.remote.child(itemTemplate.filename)
      let key = [
        self.domain.identifier.rawValue, itemTemplate.itemIdentifier.rawValue, parent.id,
        itemTemplate.filename,
      ].joined(separator: "\n")
      let requestID = SystemFileService.operationID([key])
      do {
        if itemTemplate.contentType == .folder {
          try await context.service.createFolder(target, requestID: requestID)
        } else if let url {
          let size = Int64(try url.resourceValues(forKeys: [.fileSizeKey]).fileSize ?? 0)
          progress.totalUnitCount = max(1, size)
          try await context.service.upload(
            [.init(relative: itemTemplate.filename, url: url, directory: false, size: size)],
            into: parent.remote, requestID: requestID
          ) { progress.completedUnitCount += $0 }
        } else if !options.contains(.mayAlreadyExist) {
          throw CocoaError(.fileReadNoSuchFile)
        }
      } catch let error as ServiceError where error.status == 409 {
        if let existing = try await context.index.refresh(
          parent.id, service: context.service, afterWrite: true
        ).first(where: { $0.entry.name == itemTemplate.filename }) {
          throw NSError.fileProviderErrorForCollision(with: ProviderFile(existing))
        }
        throw error
      }
      let entries = try await context.index.refresh(
        parent.id, service: context.service, afterWrite: true)
      guard let result = entries.first(where: { $0.entry.name == itemTemplate.filename }) else {
        throw NSFileProviderError(.noSuchItem)
      }
      if let manager = NSFileProviderManager(for: self.domain) {
        try? await manager.signalEnumerator(for: .workingSet)
      }
      return ProviderFile(result)
    }) {
      switch $0 {
      case .success(let item): completionHandler(item, [], false, nil)
      case .failure(let error): completionHandler(nil, [], false, error)
      }
    }
  }
  func modifyItem(
    _ item: NSFileProviderItem, baseVersion version: NSFileProviderItemVersion,
    changedFields: NSFileProviderItemFields, contents newContents: URL?,
    options: NSFileProviderModifyItemOptions, request: NSFileProviderRequest,
    completionHandler:
      @escaping (NSFileProviderItem?, NSFileProviderItemFields, Bool, Error?) -> Void
  ) -> Progress {
    if changedFields.intersection([.filename, .parentItemIdentifier, .contents]).isEmpty {
      return self.item(for: item.itemIdentifier, request: request) { current, error in
        completionHandler(current, [], false, error)
      }
    }
    guard !changedFields.contains(.filename), !changedFields.contains(.parentItemIdentifier),
      let newContents
    else {
      completionHandler(nil, [], false, CocoaError(.fileWriteNoPermission))
      return Progress()
    }
    return perform({ context, progress -> ProviderFile in
      let record = try await context.index.record(item.itemIdentifier.rawValue)
      try await context.service.updateContents(
        newContents, record: record, version: version, progress: progress)
      let siblings = try await context.index.refresh(
        record.parent, service: context.service, afterWrite: true)
      guard let current = siblings.first(where: { $0.id == record.id }) else {
        throw NSFileProviderError(.noSuchItem)
      }
      if let manager = NSFileProviderManager(for: self.domain) {
        try? await manager.signalEnumerator(for: .workingSet)
      }
      return ProviderFile(current)
    }) {
      switch $0 {
      case .success(let item): completionHandler(item, [], false, nil)
      case .failure(let error): completionHandler(nil, [], false, error)
      }
    }
  }
  func deleteItem(
    identifier: NSFileProviderItemIdentifier, baseVersion version: NSFileProviderItemVersion,
    options: NSFileProviderDeleteItemOptions, request: NSFileProviderRequest,
    completionHandler: @escaping (Error?) -> Void
  ) -> Progress {
    completionHandler(CocoaError(.fileWriteNoPermission))
    return Progress()
  }
  func enumerator(
    for containerItemIdentifier: NSFileProviderItemIdentifier, request: NSFileProviderRequest
  ) throws -> NSFileProviderEnumerator {
    try FileEnumerator(
      id: containerItemIdentifier, context: ProviderContext(domain), observations: observations)
  }
}

// One subscription per enumerator, one polling task per presented directory in this domain.
private final class FolderObservations {
  private struct Poll {
    let task: Task<Void, Never>
    var subscribers: Int
  }
  private let lock = NSLock()
  private var parents: [UUID: String] = [:]
  private var polls: [String: Poll] = [:]
  private var invalidated = false

  func subscribe(_ subscriber: UUID, itemID: String, context: ProviderContext) async {
    guard let item = try? await context.index.record(itemID) else { return }
    let parent = item.entry.isFolder ? item.id : item.parent
    lock.withLock {
      // An enumerator can be invalidated while its item identifier is being resolved.
      guard !invalidated, !Task.isCancelled else { return }
      parents[subscriber] = parent
      if polls[parent] != nil {
        polls[parent]?.subscribers += 1
      } else {
        let task = Task {
          await context.index.observeFolder(
            parent, service: context.service, manager: context.manager)
        }
        polls[parent] = Poll(task: task, subscribers: 1)
      }
    }
  }

  func unsubscribe(_ subscriber: UUID) {
    lock.withLock {
      guard let parent = parents.removeValue(forKey: subscriber) else { return }
      polls[parent]?.subscribers -= 1
      if polls[parent]?.subscribers == 0 { polls.removeValue(forKey: parent)?.task.cancel() }
    }
  }

  func invalidate() {
    lock.withLock {
      invalidated = true
      for poll in polls.values { poll.task.cancel() }
      polls.removeAll()
      parents.removeAll()
    }
  }
}

private final class FileEnumerator: NSObject, NSFileProviderEnumerator {
  let id: String
  let context: ProviderContext
  private var task: Task<Void, Never>?
  private let observations: FolderObservations
  private let subscriber = UUID()
  private let registration: Task<Void, Never>?
  init(id: NSFileProviderItemIdentifier, context: ProviderContext, observations: FolderObservations)
  {
    self.id = id.rawValue
    self.context = context
    self.observations = observations
    if id == .workingSet || id == .trashContainer {
      registration = nil
    } else {
      let subscriber = self.subscriber
      registration = Task {
        await observations.subscribe(subscriber, itemID: id.rawValue, context: context)
      }
    }
  }
  func invalidate() {
    registration?.cancel()
    observations.unsubscribe(subscriber)
    task?.cancel()
  }
  deinit {
    registration?.cancel()
    observations.unsubscribe(subscriber)
  }
  func enumerateItems(
    for observer: NSFileProviderEnumerationObserver, startingAt page: NSFileProviderPage
  ) {
    task = Task {
      do {
        let entries = try await context.index.items(id, service: context.service)
        try Task.checkCancellation()
        try context.service.checkAccount()
        observer.didEnumerate(entries.map(ProviderFile.init))
        observer.finishEnumerating(upTo: nil)
        await context.index.didPublish(entries, manager: context.manager)
      } catch { observer.finishEnumeratingWithError(filesError(error)) }
    }
  }
  func enumerateChanges(
    for observer: NSFileProviderChangeObserver, from anchor: NSFileProviderSyncAnchor
  ) {
    task = Task {
      do {
        let delta = try await context.index.changes(
          id, from: anchor, service: context.service)
        try Task.checkCancellation()
        try context.service.checkAccount()
        if !delta.removed.isEmpty { observer.didDeleteItems(withIdentifiers: delta.removed) }
        if !delta.items.isEmpty { observer.didUpdate(delta.items.map(ProviderFile.init)) }
        observer.finishEnumeratingChanges(upTo: delta.anchor, moreComing: false)
        await context.index.didPublish(delta.items, manager: context.manager)
      } catch { observer.finishEnumeratingWithError(filesError(error)) }
    }
  }
  func currentSyncAnchor(completionHandler: @escaping (NSFileProviderSyncAnchor?) -> Void) {
    Task {
      let anchor = await context.index.anchor()
      completionHandler((try? context.service.checkAccount()) == nil ? nil : anchor)
    }
  }
}
