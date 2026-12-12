import XCTest

@testable import WebFinder

final class ArchiveTests: XCTestCase {
  @MainActor func testReadOnlySourceAndDownloadPermission() async throws {
    let env = ProcessInfo.processInfo.environment
    guard env["FINDER_ARCHIVE_QA"] == "1", let server = env["FINDER_TEST_URL"],
      URL(string: server)?.host == "127.0.0.1", let password = env["FINDER_SCOPE_PASSWORD"]
    else { throw XCTSkip("Requires the disposable archive accounts.") }
    let source = FolderAddress(source: "Files", path: "/")
    let destination = FolderAddress(source: "Archive", path: "/")
    for name in ["viewer", "reader"] {
      let client = FinderClient()
      try await client.login(address: server, user: name, password: password, otp: "")
      let work = FinderWorkspace(user: try XCTUnwrap(client.profile), client: client)
      let files = try await client.contents(source)
      let file = try XCTUnwrap(files.first { $0.name == "Atlas.zip" })
      work.inspect(file, in: files)
      XCTAssertEqual(work.preview != nil, name == "reader")
      XCTAssertEqual(work.extractionSources, ["Archive"])
      do {
        try await work.extract(file, into: name == "reader" ? source : destination)
        XCTFail("Unexpected permission to extract")
      } catch let error as ServiceError { XCTAssertEqual(error.status, 403) }
      XCTAssertTrue(work.copies.jobs.isEmpty)
      if name == "reader" {
        try await work.extract(file, into: destination)
        try await work.copies.waitForJob(XCTUnwrap(work.copies.jobs.first))
      }
      try await client.logout()
    }
  }

  func testFullSuffixAndValidSiblingName() {
    func file(_ name: String) -> Entry { Entry(name: name, type: "file", size: 1, modified: nil) }
    for suffix in [".Zip", ".RAR", ".7z", ".taR", ".TAR.gZ", ".Tgz"] {
      XCTAssertEqual(file("資料.2026" + suffix).archiveStem, "資料.2026")
      XCTAssertEqual(file("資料.2026" + suffix).iconName, "zip")
      for unsafe in ["", " ", ".", "..", "../foo", "a\\b", "a\u{0}b"] {
        XCTAssertEqual(file(unsafe + suffix).archiveStem, "封存")
      }
    }
    XCTAssertNil(file("archive.gz").archiveStem)
    XCTAssertNil(file("archive.zip.txt").archiveStem)
    XCTAssertNil(FinderItem.folder(.init(source: "QA", path: "/Notes.zip")).archiveStem)
  }

  func testListingAndSearch() async throws {
    let input = """
      {"format":"zip","totalSize":20,"entries":[
        {"path":"Guide10.txt","directory":false,"size":8},
        {"path":"Notes/Readme.txt","directory":false,"size":12},
        {"path":"Notes","directory":true,"size":0},
        {"path":"Guide2.txt","directory":false,"size":0}]}
      """
    let listing = try await ArchiveListing.decode(Data(input.utf8))
    XCTAssertEqual(listing.members(in: "", matching: "").map(\.name), ["Notes", "Guide2.txt", "Guide10.txt"])
    XCTAssertEqual(listing.members(in: "Notes", matching: "").map(\.name), ["Readme.txt"])
    XCTAssertEqual(listing.members(in: "", matching: "NOTES/read").map(\.size), [12])
    XCTAssertTrue(listing.members(in: "", matching: "missing").isEmpty)
  }
}
