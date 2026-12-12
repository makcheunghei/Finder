import Foundation
import XCTest

@testable import WebFinder

final class NativeMCPManagementTests: XCTestCase {
  func testNativeHeadersIdentifyOriginAndAccountWithoutLeakingCredentials() throws {
    let server = try XCTUnwrap(URL(string: "https://finder.example.test:8443/apps/My%20Finder/"))
    let account = NativeAccount(server: server, username: "用戶+ 1", credentialID: "fixture-id")

    XCTAssertEqual(
      try NativeMCPRequest.headers(for: account),
      [
        "Origin": "https://finder.example.test:8443",
        "X-Finder-Username": "%E7%94%A8%E6%88%B6%2B%201",
      ])
  }

  func testIPv6OriginPreservesBracketsAndPort() throws {
    let server = try XCTUnwrap(URL(string: "http://[::1]:8080/finder/"))
    let account = NativeAccount(server: server, username: "member")
    XCTAssertEqual(try NativeMCPRequest.headers(for: account)["Origin"], "http://[::1]:8080")
  }

  func testRejectsInvalidOrCredentialBearingServerAddresses() throws {
    for address in [
      "https://member:secret@finder.example.test/",
      "https://finder.example.test/?token=secret",
      "https://finder.example.test/#access_token=secret",
      "finder://finder.example.test/",
      "https:///finder/",
      "/finder/",
    ] {
      let server = try XCTUnwrap(URL(string: address))
      let account = NativeAccount(server: server, username: "member")
      XCTAssertThrowsError(try NativeMCPRequest.headers(for: account))
    }
  }
}
