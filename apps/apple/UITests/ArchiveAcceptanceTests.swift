import UIKit
import XCTest

@MainActor final class ArchiveAcceptanceTests: XCTestCase {
  private let app = XCUIApplication()

  private func find(_ id: String) -> XCUIElement {
    app.descendants(matching: .any).matching(identifier: id).firstMatch
  }

  @discardableResult private func wait(_ element: XCUIElement) -> XCUIElement {
    XCTAssertTrue(element.exists || element.waitForExistence(timeout: 12), "Missing \(element)")
    return element
  }

  private func openFixture() throws {
    let env = ProcessInfo.processInfo.environment
    guard env["FINDER_ARCHIVE_QA"] == "1", let server = env["FINDER_TEST_URL"],
      let url = URL(string: server), url.host == "127.0.0.1", url.port != nil,
      let password = env["FINDER_TEST_PASSWORD"]
    else { throw XCTSkip("Requires a disposable local archive fixture.") }
    continueAfterFailure = false
    XCUIDevice.shared.orientation = .landscapeLeft
    app.launchArguments = ["-server", server, "-account", "admin"]
    app.launch()
    let account = find("accountMenu")
    if !account.waitForExistence(timeout: 3) {
      let field = wait(app.secureTextFields["loginPassword"])
      XCTAssertEqual(find("loginServer").value as? String, server)
      XCTAssertEqual(find("loginUsername").value as? String, "admin")
      field.tap()
      field.typeText(password)
      wait(app.buttons["登入 Finder"].firstMatch).tap()
      wait(account)
    }
    XCTAssertEqual(account.value as? String, "admin")
    for target in [app, XCUIApplication(bundleIdentifier: "com.apple.springboard")] {
      let later = target.buttons.matching(NSPredicate(
        format: "label IN %@", ["暫時不用", "稍後決定", "稍後再說", "Not Now", "Never for This App"]
      )).firstMatch
      if later.exists && later.isHittable { later.tap() }
    }
    let source = find("source-Files")
    if !source.waitForExistence(timeout: 3) { app.buttons["側邊欄"].tap() }
    wait(source).tap()
    wait(app.buttons["view-icons"]).tap()
  }

  func testBrowseAndExtract() throws {
    try openFixture()
    let zip = find("entry-Atlas.zip")
    let summary = find("archiveSummary")
    let current = "解壓縮至目前位置"
    let named = "解壓縮至「Atlas」"
    let choose = "選擇位置…"
    wait(zip).doubleTap()
    XCTAssertEqual(wait(summary).label, "ZIP · 3 個項目 · 20 byte")
    let notes = wait(find("archiveFolder-Notes"))
    let guide = wait(app.staticTexts["Guide.txt"])
    XCTAssertLessThan(notes.frame.maxY, guide.frame.midY)
    XCTAssertTrue(app.staticTexts["8 byte"].exists)
    for title in [current, named, choose] { XCTAssertTrue(app.buttons[title].isEnabled) }
    let capture = XCTAttachment(screenshot: XCUIScreen.main.screenshot())
    capture.name = "atlas-opening"
    capture.lifetime = .keepAlways
    add(capture)

    notes.tap()
    wait(app.staticTexts["Readme.txt"])
    XCTAssertTrue(app.staticTexts["12 byte"].exists)
    XCTAssertFalse(guide.exists)
    wait(find("archiveBack")).tap()
    wait(guide)
    let search = wait(find("archiveSearch"))
    search.tap()
    search.typeText("notes/read")
    wait(app.staticTexts["Notes/Readme.txt"])
    XCTAssertFalse(guide.exists)
    wait(find("archiveClear")).tap()
    wait(guide)
    wait(app.buttons[named]).tap()
    wait(find("entry-Atlas"))

    wait(zip).coordinate(withNormalizedOffset: CGVector(dx: 0.5, dy: 0.5)).rightClick()
    for title in [current, named, choose] { wait(app.buttons[title].firstMatch) }
    wait(app.buttons["預覽壓縮檔"].firstMatch).tap()
    wait(summary)
    wait(app.buttons[choose]).tap()
    wait(app.buttons["選擇此位置"].firstMatch)
    wait(app.buttons.matching(NSPredicate(format: "label == 'Destination' AND identifier != 'entry-Destination'")).firstMatch).tap()
    wait(app.staticTexts["Files/Destination"])
    wait(app.buttons["選擇此位置"].firstMatch).tap()
    XCTAssertTrue(summary.waitForNonExistence(timeout: 10))

    wait(zip).coordinate(withNormalizedOffset: CGVector(dx: 0.5, dy: 0.5)).rightClick()
    wait(app.buttons["快速查看"].firstMatch).tap()
    wait(summary)
    wait(app.buttons[current]).tap()
    wait(find("entry-Guide.txt"))
    wait(find("entry-Notes"))

    wait(find("source-Archive")).tap()
    for name in ["Volume.RaR", "Volume.7Z", "A+B.TaR", "A+B.TaR.Gz", "A+B.tGz"] {
      wait(find("entry-" + name)).doubleTap()
      wait(app.staticTexts["File2.txt"])
      XCTAssertTrue(app.staticTexts["1 byte"].exists)
      if name == "A+B.TaR.Gz" { XCTAssertTrue(app.buttons["解壓縮至「A+B」"].isEnabled) }
      wait(find("archiveClose")).tap()
      XCTAssertTrue(find("archiveClose").waitForNonExistence(timeout: 4))
    }
    for name in ["Broken.RaR", "Encrypted.zip", "Unsupported.zip", "Large.TGZ"] {
      wait(find("entry-" + name)).doubleTap()
      let expected = name == "Large.TGZ" ? "壓縮檔超出預覽限制。" : "無法預覽，壓縮檔可能已損壞、已加密或格式不受支援。"
      wait(app.staticTexts[expected])
      XCTAssertFalse(app.buttons[current].isEnabled)
      wait(find("archiveClose")).tap()
      XCTAssertTrue(find("archiveClose").waitForNonExistence(timeout: 4))
    }
  }
}
