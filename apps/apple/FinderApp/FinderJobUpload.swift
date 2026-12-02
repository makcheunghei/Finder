import Foundation

extension NativeCopies {
  func upload(_ urls: [URL], to folder: FolderAddress) async throws {
    guard !urls.isEmpty else { return }
    let secured = urls.filter { $0.startAccessingSecurityScopedResource() }
    defer { for url in secured { url.stopAccessingSecurityScopedResource() } }
    let entries = try FinderUpload.localInputs(urls)
    let items: [[String: Any]] = entries.map {
      [
        "toSource": folder.source, "toPath": folder.child($0.relative).path,
        "directory": $0.directory, "size": $0.size,
      ]
    }
    let job = try await submit("upload", items)
    try await supply(job.id, entries: entries, verify: false)
  }
  func supplyInputs(_ id: String, urls: [URL]) async throws {
    let secured = urls.filter { $0.startAccessingSecurityScopedResource() }
    defer { for url in secured { url.stopAccessingSecurityScopedResource() } }
    try await supply(id, entries: FinderUpload.localInputs(urls), verify: true)
  }
  private func supply(_ id: String, entries: [UploadSource], verify: Bool) async throws {
    try await FinderUpload.supply(id, entries: entries, verify: verify) {
      route, method, query, bytes in
      try await self.send(route, method: method, query: query, bytes: bytes)
    }
    wake += 1
  }
}
