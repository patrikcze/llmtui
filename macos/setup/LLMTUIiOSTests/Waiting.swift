import Foundation
@testable import LLMTUIiOS

/// Waits until `condition` holds, yielding so the app model's tasks can run,
/// and gives up after `timeout`. Bounded by time rather than by a number of
/// yields, so a slow CI simulator gets the same chance as a fast Mac.
@MainActor
func waitUntil(timeout: Duration = .seconds(30), _ condition: () -> Bool) async -> Bool {
    let clock = ContinuousClock()
    let deadline = clock.now.advanced(by: timeout)
    while !condition() {
        if clock.now >= deadline { return false }
        await Task.yield()
    }
    return true
}

/// Suites run at the same time, and `SafeWebFetcher` keeps its downloader and
/// recent pages for the whole app. A test that replaces them holds this.
@MainActor
enum SharedWebFetcher {
    private static var isTaken = false

    static func acquire() async {
        while isTaken { try? await Task.sleep(for: .milliseconds(5)) }
        isTaken = true
    }

    /// Puts the real downloader back.
    static func release() {
        SafeWebFetcher.download = WebDownload()
        SafeWebFetcher.clearRecentDocuments()
        isTaken = false
    }
}
