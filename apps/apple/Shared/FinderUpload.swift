import CryptoKit
import Foundation

struct UploadSource {
  let relative: String
  let url: URL
  let directory: Bool
  let size: Int64
}
private struct InputReceipt: Decodable {
  let ordinal: Int, name: String, size: Int64, offset: Int64, ready: Bool, chunks: [String]?
}
enum FinderUpload {
  static func localInputs(_ urls: [URL]) throws -> [UploadSource] {
    var entries: [UploadSource] = []
    func visit(_ url: URL, _ relative: String) throws {
      let values = try url.resourceValues(forKeys: [
        .isRegularFileKey, .isDirectoryKey, .isSymbolicLinkKey, .fileSizeKey,
      ])
      guard values.isSymbolicLink != true,
        values.isRegularFile == true || values.isDirectory == true
      else { throw ServiceError(status: 400, message: "請選取普通檔案或資料夾。") }
      let dir = values.isDirectory == true
      entries.append(
        .init(
          relative: relative, url: url, directory: dir, size: dir ? 0 : Int64(values.fileSize ?? 0))
      )
      if dir {
        for child in try FileManager.default.contentsOfDirectory(
          at: url, includingPropertiesForKeys: nil)
        { try visit(child, relative + "/" + child.lastPathComponent) }
      }
    }
    for url in urls { try visit(url, url.lastPathComponent) }
    return entries
  }
  static func supply(
    _ id: String, entries: [UploadSource], verify: Bool,
    send: (String, String, [String: String], Data?) async throws -> Data,
    received: (Int64) -> Void = { _ in }
  ) async throws {
    let route = "finder/jobs/" + id + "/input"
    let part = 4 * 1024 * 1024
    let data = try await send(route, "GET", ["verify": String(verify)], nil)
    let input = try JSONDecoder().decode([InputReceipt].self, from: data).filter { !$0.ready }
    for target in input {
      let matches = entries.filter {
        !$0.directory && $0.size == target.size && target.name.hasSuffix("/" + $0.relative)
      }
      guard matches.count == 1, let local = matches.first,
        input.filter({ $0.size == local.size && $0.name.hasSuffix("/" + local.relative) }).count
          == 1
      else { throw ServiceError(status: 409, message: "請選取相符的原檔。有同名檔案時請選取原資料夾。") }
      let file = try FileHandle(forReadingFrom: local.url)
      defer { try? file.close() }
      for (index, hash) in (target.chunks ?? []).enumerated() {
        let length = min(part, Int(target.offset) - index * part)
        let bytes = try file.read(upToCount: length) ?? Data()
        guard SHA256.hash(data: bytes).map({ String(format: "%02x", $0) }).joined() == hash else {
          throw ServiceError(status: 409, message: "所選檔案與已接收內容不符，請選取原檔。")
        }
      }
      var offset = target.offset
      try file.seek(toOffset: UInt64(offset))
      repeat {
        let length = Int(min(Int64(part), target.size - offset))
        let bytes = length > 0 ? try file.read(upToCount: length) ?? Data() : Data()
        guard bytes.count == length else { throw ServiceError(status: 409, message: "檔案大小已變更。") }
        let data: Data
        do {
          data = try await send(
            route + "/" + String(target.ordinal), "PUT", ["offset": String(offset)], bytes)
        } catch let failure as ServiceError where failure.status == 409 {
          var job = try JSONDecoder().decode(
            SystemFileJob.self, from: await send("finder/jobs/" + id, "GET", [:], nil))
          guard ["paused", "pausing", "cancelling", "cancelled", "completed"].contains(job.state)
          else { throw failure }
          while ["paused", "pausing", "cancelling"].contains(job.state) {
            try await Task.sleep(for: .milliseconds(450))
            job = try JSONDecoder().decode(
              SystemFileJob.self, from: await send("finder/jobs/" + id, "GET", [:], nil))
          }
          if job.state == "cancelled" || job.state == "completed" { return }
          if job.state == "waiting" {
            try file.seek(toOffset: UInt64(offset))
            continue
          }
          throw failure
        }
        let receipt = try JSONDecoder().decode(InputReceipt.self, from: data)
        guard receipt.offset == offset + Int64(length) else {
          throw ServiceError(status: 409, message: "請重新取得已接收位置。")
        }
        offset = receipt.offset
        received(Int64(length))
      } while offset < target.size
    }
  }
}
