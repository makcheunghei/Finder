import UIKit
import XCTest

@MainActor final class NativeAvatarTests: XCTestCase {
  private let app = XCUIApplication()
  private let environment = ProcessInfo.processInfo.environment

  private func element(_ id: String) -> XCUIElement {
    app.descendants(matching: .any).matching(identifier: id).firstMatch
  }

  private func tap(_ id: String) {
    let target = element(id)
    XCTAssertTrue(target.waitForExistence(timeout: 10), id)
    if !target.isHittable { app.swipeUp() }
    target.tap()
  }

  private enum ColorSample { case green, purple }

  // Sample the actual rendered menu or sheet badge, including its crop and tint.
  private func displays(_ color: ColorSample, in view: XCUIElement) -> Bool {
    guard view.exists, let image = view.screenshot().image.cgImage else { return false }
    var pixels = [UInt8](repeating: 0, count: 32 * 32 * 4)
    return pixels.withUnsafeMutableBytes { bytes in
      guard
        let context = CGContext(
          data: bytes.baseAddress, width: 32, height: 32, bitsPerComponent: 8, bytesPerRow: 128,
          space: CGColorSpaceCreateDeviceRGB(),
          bitmapInfo: CGImageAlphaInfo.premultipliedLast.rawValue)
      else { return false }
      context.draw(image, in: CGRect(x: 0, y: 0, width: 32, height: 32))
      var matching = 0
      for offset in stride(from: 0, to: bytes.count, by: 4) {
        let red = Int(bytes[offset])
        let green = Int(bytes[offset + 1])
        let blue = Int(bytes[offset + 2])
        let matches =
          color == .green
          ? green > 130 && green - red > 75 && green - blue > 65
          : red > 145 && blue > 145 && red - green > 65 && blue - green > 65
        if matches { matching += 1 }
      }
      return matching >= 100
    }
  }

  private func capture(_ view: XCUIElement, as name: String) {
    let attachment = XCTAttachment(screenshot: view.screenshot())
    attachment.name = name
    attachment.lifetime = .keepAlways
    add(attachment)
  }

  private func waitForColor(_ color: ColorSample, in id: String) {
    let view = element(id)
    XCTAssertTrue(view.waitForExistence(timeout: 10))
    let limit = Date().addingTimeInterval(12)
    repeat {
      if displays(color, in: view) { return }
      RunLoop.current.run(until: Date().addingTimeInterval(0.25))
    } while Date() < limit
    XCTFail("Missing expected image pixels in " + id)
  }

  private func passwordLogin(_ username: String, _ password: String) {
    tap("loginUsername")
    element("loginUsername").typeText(username)
    tap("loginPassword")
    element("loginPassword").typeText(password)
    app.buttons["登入 Finder"].tap()
    let activeMenu = app.descendants(matching: .any)
      .matching(NSPredicate(format: "identifier == 'accountMenu' AND value == %@", username))
      .firstMatch
    XCTAssertTrue(activeMenu.waitForExistence(timeout: 12))
    // Resume the signed-in session outside any Password AutoFill prompt.
    app.terminate()
    app.launch()
    XCTAssertEqual(element("accountMenu").value as? String, username)
  }

  private func openAccount() {
    tap("accountMenu")
    app.buttons["帳號"].tap()
    XCTAssertTrue(element("changeAvatar").waitForExistence(timeout: 8))
  }

  private func chooseFixture(fromPhotos: Bool) {
    tap("changeAvatar")
    app.buttons[fromPhotos ? "從相片圖庫選取" : "從檔案選取"].tap()
    if fromPhotos {
      let asset = app.images.matching(identifier: "PXGGridLayout-Info").firstMatch
      XCTAssertTrue(
        asset.waitForExistence(timeout: 12), "Seed the green photo as the newest simulator photo")
      XCTAssertTrue(displays(.green, in: asset), "Select only the seeded test picture")
      capture(asset, as: "Photos-selected-green-thumbnail")
      asset.tap()
    } else {
      let doc = app.descendants(matching: .any).matching(
        NSPredicate(format: "label BEGINSWITH 'Finder081-Green'")
      ).firstMatch
      if !doc.waitForExistence(timeout: 2) {
        let browse = app.buttons.matching(NSPredicate(format: "label IN %@", ["Browse", "瀏覽"]))
          .firstMatch
        if browse.exists && browse.isHittable { browse.tap() }
        let local = app.descendants(matching: .any).matching(
          NSPredicate(
            format: "label IN %@",
            ["On My iPad", "On My iPhone", "我的iPad", "我的iPhone", "我的 iPad", "我的 iPhone"])
        ).firstMatch
        if local.waitForExistence(timeout: 3) { local.tap() }
      }
      XCTAssertTrue(
        doc.waitForExistence(timeout: 12), "Seed Finder081-Green.jpg in simulator Files")
      capture(doc, as: "Files-selected-Finder081-Green")
      doc.tap()
    }
  }

  private func notifyBrowser(_ action: String) async throws {
    guard let address = environment["FINDER_AVATAR_PEER_URL"], let peer = URL(string: address)
    else { return }
    var request = URLRequest(url: peer.appending(path: action))
    request.httpMethod = "POST"
    request.timeoutInterval = 45
    let (_, response) = try await URLSession.shared.data(for: request)
    XCTAssertEqual((response as? HTTPURLResponse)?.statusCode, 204, "Browser peer " + action)
  }

  func testPickSwitchAndResetAvatar() async throws {
    guard let server = environment["FINDER_LOGIN_URL"],
      let writer = environment["FINDER_LOGIN_USER"],
      let writerPassword = environment["FINDER_LOGIN_PASSWORD"],
      let reader = environment["FINDER_SECOND_USER"],
      let readerPassword = environment["FINDER_SECOND_PASSWORD"],
      let picker = environment["FINDER_AVATAR_PICKER"]
    else {
      throw XCTSkip("Requires dedicated accounts, a seeded simulator image and a picker selection.")
    }
    continueAfterFailure = false
    app.launchArguments = ["-server", server]
    app.launch()
    passwordLogin(writer, writerPassword)
    openAccount()
    chooseFixture(fromPhotos: picker == "photos")
    waitForColor(.green, in: "accountAvatar")
    capture(element("accountAvatar"), as: "Native-account-picker-result")
    app.buttons["完成"].tap()
    waitForColor(.green, in: "accountMenu")
    capture(element("accountMenu"), as: "Native-toolbar-picker-result")
    openAccount()
    tap("addNativeAccount")
    passwordLogin(reader, readerPassword)
    XCTAssertFalse(displays(.green, in: element("accountMenu")))
    openAccount()
    XCTAssertEqual(element("accountAvatar").label, "帳戶縮寫")
    tap("switch-" + writer)
    waitForColor(.green, in: "accountMenu")
    if environment["FINDER_AVATAR_PEER_URL"] != nil {
      XCUIDevice.shared.press(.home)
      try await notifyBrowser("native-green")
      app.activate()
      waitForColor(.purple, in: "accountMenu")
      capture(element("accountMenu"), as: "Native-toolbar-from-browser")
      openAccount()
      waitForColor(.purple, in: "accountAvatar")
    } else {
      openAccount()
    }
    tap("changeAvatar")
    app.buttons["重設頭像"].tap()
    let fallback = app.descendants(matching: .any).matching(
      NSPredicate(format: "identifier == 'accountAvatar' AND label == '帳戶縮寫'")
    ).firstMatch
    XCTAssertTrue(fallback.waitForExistence(timeout: 8))
    app.buttons["完成"].tap()
    XCTAssertFalse(displays(.green, in: element("accountMenu")))
    XCTAssertFalse(displays(.purple, in: element("accountMenu")))
    try await notifyBrowser("native-reset")
  }
}
