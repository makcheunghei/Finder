import UIKit
import XCTest

@MainActor final class PhoneTransferAAcceptanceTests: XCTestCase {
  private let app = XCUIApplication()

  func testTransferAControlsAndSpeedStates() async throws {
    try XCTSkipUnless(UIDevice.current.userInterfaceIdiom == .phone)
    let env = ProcessInfo.processInfo.environment
    guard let base = env["FINDER_PHONE_TRANSFER_URL"].flatMap(URL.init(string:)),
      base.scheme == "http", base.host == "127.0.0.1",
      let user = env["FINDER_PHONE_TRANSFER_USER"], let password = env["FINDER_PHONE_TRANSFER_PASSWORD"]
    else { throw XCTSkip("Supply the loopback iPhone Transfer A fixture.") }
    continueAfterFailure = false
    XCUIDevice.shared.orientation = .portrait
    app.launchArguments = [
      "-server", base.absoluteString, "-account", user,
      "-AppleLanguages", "(zh-Hant-HK)", "-AppleLocale", "zh_Hant_HK",
    ]
    app.launch()
    let source = element("source-Files")
    if !source.waitForExistence(timeout: 2) {
      let field = require("loginPassword")
      field.tap()
      field.typeText(password)
      app.buttons["登入 Finder"].tap()
    }
    XCTAssertTrue(source.waitForExistence(timeout: 15))
    for surface in [XCUIApplication(bundleIdentifier: "com.apple.springboard"), app] {
      let later = surface.buttons.matching(NSPredicate(
        format: "label IN %@", ["稍後決定", "稍後再說", "Not Now", "Never for This App"]
      )).firstMatch
      if later.isHittable { later.tap(); break }
    }
    let toggle = require("copyProgressButton")
    expect(toggle, valueStartingWith: "2 項工作")
    // The accessibility frame is converted from screen coordinates and can round below 44.
    let frame = toggle.frame
    let roundingTolerance: CGFloat = 1e-6
    XCTAssertGreaterThanOrEqual(frame.width + roundingTolerance, 44)
    XCTAssertGreaterThanOrEqual(frame.height + roundingTolerance, 44)
    shot("iphone-transfer-a-dual-ring")
    toggle.coordinate(withNormalizedOffset: CGVector(dx: 0.5, dy: 0.06)).tap()

    XCTAssertEqual(require("transfer-active-count").label, "2 項工作")
    XCTAssertEqual(require("title-copy").label, "複製 3 個項目")
    XCTAssertEqual(require("title-move").label, "搬移 2 個項目")
    XCTAssertEqual(require("percent-copy").label, "64%")
    XCTAssertEqual(require("percent-move").label, "28%")
    XCTAssertEqual(require("track-copy").value as? String, "640 MB / 1000 MB")
    XCTAssertEqual(require("track-move").value as? String, "224 MB / 800 MB")
    XCTAssertEqual(require("rate-copy").label, "傳輸速度 24.0 MB/s")
    XCTAssertEqual(require("rate-move").label, "傳輸速度 8.5 MB/s")
    shot("iphone-transfer-a-normal")

    let history = require("transfer-history")
    XCTAssertEqual(history.value as? String, "1 項工作紀錄")
    XCTAssertFalse(element("copyRow-history").exists)
    history.tap()
    _ = require("copyRow-history")
    XCTAssertEqual(history.label, "收起工作紀錄")
    history.tap()
    XCTAssertTrue(element("copyRow-history").waitForNonExistence(timeout: 5))

    try await mode("rate-edge", at: base)
    expect(element("rate-copy"), label: "傳輸速度 — MB/s")
    expect(element("rate-move"), label: "傳輸速度 0.0 MB/s")
    shot("iphone-transfer-a-unknown-zero")
    try await mode("normal", at: base)
    expect(element("rate-copy"), label: "傳輸速度 24.0 MB/s")

    let pause = require("pause-copy")
    pause.tap()
    expect(pause, label: "繼續複製")
    expect(require("copyRow-copy").staticTexts["status-copy"], label: "已暫停")
    XCTAssertEqual(require("percent-copy").label, "64%")
    XCTAssertTrue(element("rate-copy").waitForNonExistence(timeout: 5))
    shot("iphone-transfer-a-paused")

    require("hideCopyProgress").tap()
    XCTAssertTrue(element("copyRow-copy").waitForNonExistence(timeout: 5))
    require("copyProgressButton").coordinate(withNormalizedOffset: CGVector(dx: 0.5, dy: 0.94)).tap()
    expect(require("pause-copy"), label: "繼續複製")
    XCTAssertTrue(element("rate-copy").waitForNonExistence(timeout: 5))
    pause.tap()
    expect(element("rate-copy"), label: "傳輸速度 24.0 MB/s")

    require("job-items-copy").tap()
    XCTAssertTrue(app.navigationBars["工作項目"].waitForExistence(timeout: 8))
    app.navigationBars["工作項目"].buttons["完成"].tap()

    let cancel = require("copyRow-copy").buttons["取消複製"]
    cancel.tap()
    let confirm = app.buttons["確定取消"]
    XCTAssertTrue(confirm.waitForExistence(timeout: 8))
    let back = app.buttons["返回"]
    if back.exists {
      back.tap()
    } else {
      // The centered popover overlays the navigation bar in the medium detent.
      let outside = app.windows.firstMatch.coordinate(withNormalizedOffset: CGVector(dx: 0.94, dy: 0.69))
      XCTAssertFalse(confirm.frame.contains(outside.screenPoint))
      outside.tap()
    }
    XCTAssertTrue(confirm.waitForNonExistence(timeout: 5))
    XCTAssertEqual(require("transfer-active-count").label, "2 項工作")
    expect(element("rate-copy"), label: "傳輸速度 24.0 MB/s")
    cancel.tap()
    XCTAssertTrue(confirm.waitForExistence(timeout: 8))
    confirm.tap()
    expect(element("transfer-active-count"), label: "1 項工作")
    XCTAssertTrue(element("copyRow-copy").waitForNonExistence(timeout: 5))
    history.tap()
    expect(require("copyRow-copy").staticTexts["status-copy"], label: "已停止")
    XCTAssertFalse(element("rate-copy").exists)
    history.tap()

    let stop = require("copyRow-move").buttons["停止餘下項目"]
    stop.tap()
    app.buttons["確定停止"].tap()
    expect(element("transfer-active-count"), label: "0 項工作")
    require("hideCopyProgress").tap()
    expect(require("copyProgressButton"), valueStartingWith: "0 項工作")
    shot("iphone-transfer-a-idle")
  }

  private func element(_ id: String) -> XCUIElement {
    app.descendants(matching: .any).matching(identifier: id).firstMatch
  }

  private func require(_ id: String) -> XCUIElement {
    let item = element(id)
    XCTAssertTrue(item.waitForExistence(timeout: 10), id)
    return item
  }

  private func expect(_ item: XCUIElement, label: String) {
    let predicate = NSPredicate(format: "exists == true AND label == %@", label)
    XCTAssertEqual(XCTWaiter.wait(for: [XCTNSPredicateExpectation(predicate: predicate, object: item)], timeout: 8), .completed, label)
  }

  private func expect(_ item: XCUIElement, valueStartingWith prefix: String) {
    let predicate = NSPredicate(format: "exists == true AND value BEGINSWITH %@", prefix)
    XCTAssertEqual(XCTWaiter.wait(for: [XCTNSPredicateExpectation(predicate: predicate, object: item)], timeout: 8), .completed, prefix)
  }

  private func mode(_ name: String, at base: URL) async throws {
    var request = URLRequest(url: base.appending(path: "__qa/mode"))
    request.httpMethod = "POST"
    request.httpBody = try JSONEncoder().encode(["mode": name])
    let (_, response) = try await URLSession.shared.data(for: request)
    XCTAssertEqual((response as? HTTPURLResponse)?.statusCode, 200)
  }

  private func shot(_ name: String) {
    let capture = XCTAttachment(screenshot: XCUIScreen.main.screenshot())
    capture.name = name
    capture.lifetime = .keepAlways
    add(capture)
  }
}
