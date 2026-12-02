import XCTest

@MainActor final class FinderDesktopTests: XCTestCase {
  func testDocumentWindowsAndFinderTabs() throws {
    let env = ProcessInfo.processInfo.environment
    guard let base = env["FINDER_TEST_URL"], let user = env["FINDER_TEST_USER"],
      let password = env["FINDER_TEST_PASSWORD"], let folder = env["FINDER_DESKTOP_FOLDER"]
    else {
      throw XCTSkip("Requires a scoped Finder fixture with note.txt and a two-page pages.pdf.")
    }
    continueAfterFailure = false
    let pad = UIDevice.current.userInterfaceIdiom == .pad
    XCUIDevice.shared.orientation = pad ? .landscapeLeft : .portrait
    let app = XCUIApplication()
    app.launchArguments = ["-server", base, "-account", user]
    app.launch()
    func element(_ id: String) -> XCUIElement {
      app.descendants(matching: .any).matching(identifier: id).firstMatch
    }
    func wait(_ id: String, file: StaticString = #filePath, line: UInt = #line) -> XCUIElement {
      let e = element(id)
      XCTAssertTrue(e.waitForExistence(timeout: 10), id, file: file, line: line)
      return e
    }
    func open(_ name: String) {
      let item = wait("entry-" + name)
      if pad || name != folder { item.doubleTap() } else { item.tap() }
    }
    let source = element("source-Files")
    if !source.waitForExistence(timeout: 3) {
      let input = wait("loginPassword")
      input.tap()
      input.typeText(password)
      app.buttons["登入 Finder"].tap()
    }
    wait("source-Files").tap()
    open(folder)
    if pad {
      wait("entry-note.txt").tap()
      app.typeKey(" ", modifierFlags: [])
      _ = wait("previewText")
      app.typeKey(" ", modifierFlags: [])
      XCTAssertTrue(element("previewDone").waitForNonExistence(timeout: 5))
    } else {
      wait("createMenu").tap()
      app.buttons["選取"].tap()
      let file = wait("entry-note.txt")
      file.tap()
      XCTAssertTrue(file.isSelected)
      XCTAssertFalse(element("previewDone").exists)
      app.buttons["完成"].tap()
    }
    open("pages.pdf")
    XCTAssertEqual(wait("pdfPage").label, "第 1 / 2 頁")
    app.buttons["PDF 下一頁"].tap()
    XCTAssertEqual(wait("pdfPage").label, "第 2 / 2 頁")
    // Tap outside the content itself. This must minimise and keep the PDFKit view alive.
    let outside = wait("previewBackdrop").coordinate(
      withNormalizedOffset: CGVector(dx: 0.005, dy: 0.50))
    outside.tap()
    XCTAssertTrue(element("pdfPage").waitForNonExistence(timeout: 5))
    if !pad {
      let note = wait("entry-note.txt")
      note.press(forDuration: 0.8)
      XCTAssertTrue(app.buttons["打開預覽視窗"].exists)
      app.buttons["快速查看"].tap()
      _ = wait("previewText")
      wait("previewDone").tap()
      note.tap()
      wait("openIndependentPreview").tap()
      _ = wait("previewText")
      wait("closePreviewWindow").tap()
      open("note.txt")
    } else {
      open("note.txt")
    }
    XCTAssertFalse(wait("previewText").label.isEmpty)
    _ = wait("dockPreview-note.txt")
    _ = wait("windowQuickLook")
    wait("dockPreview-pages.pdf").tap()
    XCTAssertEqual(wait("pdfPage").label, "第 2 / 2 頁")
    let shot = XCTAttachment(screenshot: app.screenshot())
    shot.name = pad ? "iPad-Dock-PDF" : "iPhone-Dock-PDF"
    shot.lifetime = .keepAlways
    add(shot)
    wait("windowQuickLook").tap()
    wait("previewDone").tap()
    wait("minimisePreviewWindow").tap()
    app.typeKey("t", modifierFlags: .command)
    XCTAssertEqual(app.buttons.matching(identifier: "dockTab-" + folder).count, 2)
    wait("newFinderTab").tap()
    XCTAssertEqual(app.buttons.matching(identifier: "dockTab-" + folder).count, 3)
    wait("closeFinderTab").tap()
    XCTAssertEqual(app.buttons.matching(identifier: "dockTab-" + folder).count, 2)
    if pad {
      wait("source-Archive").tap()
    } else {
      app.tabBars.firstMatch.buttons["最近項目"].tap()
    }
    wait("dockTab-" + folder).tap()
    _ = wait("entry-pages.pdf")
    XCTAssertFalse(element("minimiseFinderTab").exists)
    wait("accountMenu").tap()
    app.buttons["設定"].tap()
    XCTAssertTrue(app.staticTexts["目前帳戶"].waitForExistence(timeout: 5))
    app.buttons["完成"].tap()
    wait("accountMenu").tap()
    app.buttons["帳號"].tap()
    _ = wait("addNativeAccount")
    app.buttons["完成"].tap()
    if !pad {
      let bar = app.tabBars.firstMatch
      wait("phoneSearch").tap()
      XCTAssertTrue(bar.buttons["搜尋"].isSelected)
      XCTAssertTrue(element("accountMenu").exists)
      bar.buttons["最近項目"].tap()
      bar.buttons["瀏覽"].tap()
      _ = wait("entry-note.txt")
    }
    if let reader = env["FINDER_READER_USER"], let secret = env["FINDER_READER_PASSWORD"] {
      wait("accountMenu").tap()
      app.buttons["帳號"].tap()
      let saved = element("switch-" + reader)
      if saved.exists {
        saved.tap()
      } else {
        wait("addNativeAccount").tap()
      }
      if element("loginPassword").waitForExistence(timeout: 2) {
        let username = wait("loginUsername")
        username.tap()
        username.typeKey("a", modifierFlags: .command)
        username.typeText(reader)
        let input = wait("loginPassword")
        input.tap()
        input.typeText(secret)
        app.buttons["登入 Finder"].tap()
      }
      let decline = app.buttons["暫時不用"]
      if decline.waitForExistence(timeout: 2) { decline.tap() }
      let menu = wait("accountMenu")
      XCTAssertEqual(menu.value as? String, reader)
      XCTAssertFalse(element("dockPreview-pages.pdf").exists)
      XCTAssertFalse(element("dockPreview-note.txt").exists)
      XCTAssertFalse(element("dockTab-" + folder).exists)
      menu.tap()
      app.buttons["帳號"].tap()
      wait("switch-" + user).tap()
      XCTAssertEqual(wait("accountMenu").value as? String, user)
      XCTAssertFalse(element("dockTab-" + folder).exists)
    }
  }
}
