import XCTest

/// On-device chat through the real screens, with a scripted engine and
/// temporary storage (see LocalUITestSupport.swift). No server, no model.
final class OnDeviceUITests: XCTestCase {
    @MainActor private func launch(_ extra: [String] = []) -> XCUIApplication {
        continueAfterFailure = false
        let app = XCUIApplication()
        app.launchArguments = ["-llmtui-ui-test-local"] + extra
        app.launch()
        return app
    }

    @MainActor private func chooseAppleModel(_ app: XCUIApplication) {
        XCTAssertTrue(app.buttons["On This Device"].waitForExistence(timeout: 10))
        app.buttons["On This Device"].tap()
        XCTAssertTrue(app.staticTexts["Apple Intelligence"].waitForExistence(timeout: 5))
        app.buttons["Use This Model"].tap()
        XCTAssertTrue(app.staticTexts["Selected"].waitForExistence(timeout: 5))
        app.buttons["Done"].tap()
    }

    @MainActor private func send(_ text: String, _ app: XCUIApplication) {
        let field = app.textFields["Message"].exists ? app.textFields["Message"] : app.textViews["Message"]
        XCTAssertTrue(field.waitForExistence(timeout: 5))
        field.tap()
        field.typeText(text)
        app.buttons["Send"].tap()
    }

    @MainActor private func shows(_ text: String, _ app: XCUIApplication, timeout: TimeInterval = 10) -> Bool {
        app.descendants(matching: .any).matching(NSPredicate(format: "label CONTAINS %@", text)).firstMatch.waitForExistence(timeout: timeout)
    }

    @MainActor func testFirstChatWithoutAServer() {
        let app = launch()
        chooseAppleModel(app)
        app.buttons["New Chat"].firstMatch.tap()
        XCTAssertTrue(shows("stays on this device", app))
        XCTAssertFalse(app.buttons["Attach"].exists, "tools and attachments are not offered")
        send("hello", app)
        XCTAssertTrue(shows("Scripted reply 1 to: hello", app))
        send("again", app)
        XCTAssertTrue(shows("Scripted reply 2 to: again", app))
        let shot = XCTAttachment(screenshot: app.screenshot())
        shot.name = "on-device-chat"
        shot.lifetime = .keepAlways
        add(shot)
    }

    @MainActor func testStopLabelsTheReplyAndOffersARetry() {
        let app = launch()
        chooseAppleModel(app)
        app.buttons["New Chat"].firstMatch.tap()
        send("slow please", app)
        XCTAssertTrue(shows("more more", app))
        app.buttons["Stop"].firstMatch.tap()
        XCTAssertTrue(shows("Stopped before it finished", app, timeout: 3))
        XCTAssertTrue(app.buttons["Try Again"].waitForExistence(timeout: 5))
        let shot = XCTAttachment(screenshot: app.screenshot())
        shot.name = "on-device-stopped"
        shot.lifetime = .keepAlways
        add(shot)
    }

    /// Manage Models at the largest text size: every action stays reachable.
    @MainActor func testManageModelsWithLargeText() {
        let app = launch(["-UIPreferredContentSizeCategoryName", "UICTContentSizeCategoryAccessibilityXXXL"])
        app.tabBars.buttons["Providers"].tap()
        app.buttons.matching(NSPredicate(format: "label CONTAINS 'Manage Models'")).firstMatch.tap()
        let toggle = app.switches["Downloaded Models"]
        for _ in 0..<6 where !toggle.isHittable { app.swipeUp() }
        XCTAssertTrue(toggle.isHittable)
        XCTAssertEqual(toggle.value as? String, "0", "downloads are opt-in")
        toggle.switches.firstMatch.tap()
        let download = app.buttons["Download"].firstMatch
        for _ in 0..<8 where !download.isHittable { app.swipeUp() }
        XCTAssertTrue(download.isHittable)
        let shot = XCTAttachment(screenshot: app.screenshot())
        shot.name = "manage-models-large-text"
        shot.lifetime = .keepAlways
        add(shot)
    }
}
