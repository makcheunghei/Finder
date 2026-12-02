import CryptoKit
import FileProvider
import Foundation

extension SystemFileService {
  static func operationID(_ parts: [String]) -> String {
    let digest = Array(SHA256.hash(data: Data(parts.joined(separator: "\n").utf8)).prefix(16))
    var bytes = UUID().uuid
    withUnsafeMutableBytes(of: &bytes) { buffer in
      digest.withUnsafeBytes { buffer.copyMemory(from: $0) }
    }
    return UUID(uuid: bytes).uuidString
  }
  private func fingerprint(_ file: URL) throws -> String {
    let handle = try FileHandle(forReadingFrom: file)
    defer { try? handle.close() }
    var hash = SHA256()
    while let bytes = try handle.read(upToCount: 1024 * 1024), !bytes.isEmpty {
      try Task.checkCancellation()
      hash.update(data: bytes)
    }
    return hash.finalize().map { String(format: "%02x", $0) }.joined()
  }
  func updateContents(
    _ url: URL, record: ProviderRecord, version: NSFileProviderItemVersion, progress: Progress
  ) async throws {
    guard record.rights.modify == true, record.rights.create == true, record.rights.delete == true,
      record.rights.download == true, !record.entry.isFolder
    else { throw CocoaError(.fileWriteNoPermission) }
    let parent = record.remote.parent
    let size = Int64(try url.resourceValues(forKeys: [.fileSizeKey]).fileSize ?? 0)
    let checksum = try fingerprint(url)
    let key = [account.key, record.id, version.contentVersion.base64EncodedString(), checksum]
    let staged = ".FinderEdit-" + Self.operationID(key + ["stage"])
    let staging = parent.child(staged)
    func original() async throws -> Entry {
      guard
        let entry = try await list(parent).first(where: {
          $0.name == record.entry.name && !$0.isFolder
        })
      else {
        throw NSFileProviderError(.noSuchItem)
      }
      return entry
    }
    let before = try await original()
    if ProviderFile.contentVersion(before) != version.contentVersion {
      if before.size == size {
        let current = try await download(record.remote, to: FileManager.default.temporaryDirectory)
        defer { try? FileManager.default.removeItem(at: current) }
        if try fingerprint(current) == checksum { return }
      }
      throw CocoaError(.fileWriteFileExists)
    }
    progress.totalUnitCount = max(1, size)
    try await upload(
      [.init(relative: staged, url: url, directory: false, size: size)], into: parent,
      requestID: Self.operationID(key + ["upload"])
    ) { progress.completedUnitCount += $0 }
    // The move job's conflict token binds the server operation to this specific destination revision.
    let move = try await submit(
      "move",
      items: [
        [
          "fromSource": staging.source, "fromPath": staging.path,
          "toSource": record.source, "toPath": record.path,
        ]
      ],
      requestID: Self.operationID(key + ["publish"]))
    do {
      try await wait(move) { conflict in
        guard conflict.source == record.source, conflict.path == record.path,
          conflict.choices.contains("replace"),
          ProviderFile.contentVersion(try await original()) == version.contentVersion
        else { throw CocoaError(.fileWriteFileExists) }
        _ = try await self.send(
          "finder/jobs/" + move.id + "/resolve", "POST",
          json: ["token": conflict.token, "choice": "replace", "applyAll": false])
      }
    } catch let error as CocoaError where error.code == .fileWriteFileExists {
      _ = try? await send("finder/jobs/" + move.id + "/cancel", "POST")
      if let cleanup = try? await submit(
        "trash", items: [["fromSource": staging.source, "fromPath": staging.path]],
        requestID: Self.operationID(key + ["discard"]))
      {
        try? await wait(cleanup)
      }
      throw error
    }
  }
}
