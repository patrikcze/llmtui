import SwiftUI
import Testing
import UIKit
@testable import LLMTUIiOS

/// A wrapped table cell must get the height its text needs, or the next
/// row's text is drawn over it. Seen with three-line cells in a real reply.
@MainActor
struct MarkdownTableLayoutTests {
    private let rows = [
        ["Range breadth", "Very wide—different plant families, oxidation spectrum, herbal infusions"],
        ["Seasonal rotation", "Natural (spring sencha, winter chai, autumnal pu-erh)"],
        ["Daily decision depth", "Leaf choice = flavor + caffeine + ritual mood, chosen fresh every morning"],
    ]

    /// Height SwiftUI gives a cell's text when it wraps at `width` points.
    private func textHeight(_ text: String, width: CGFloat, bold: Bool = false) -> CGFloat {
        let view = Text(text).font(bold ? .subheadline.bold() : .subheadline)
            .fixedSize(horizontal: false, vertical: true)
            .frame(width: width, alignment: .leading)
        return UIHostingController(rootView: view)
            .sizeThatFits(in: CGSize(width: width, height: .greatestFiniteMagnitude)).height
    }

    @Test(arguments: [CGFloat(320), 390, 700])
    func wrappedCellsGetTheHeightTheirTextNeeds(screenWidth: CGFloat) {
        let host = UIHostingController(rootView: MobileMarkdownTableView(headers: ["", "Tea"], rows: rows))
        let size = host.sizeThatFits(in: CGSize(width: screenWidth, height: .greatestFiniteMagnitude))
        // Text is never wider than the column maximum, so each long cell
        // wraps at least as much as at that width; 8 points of padding.
        let width = MobileMarkdownTableView.maxColumnWidth
        let needed = rows.reduce(textHeight("Tea", width: width, bold: true) + 16) { total, row in
            total + row.map { textHeight($0, width: width) }.max()! + 16
        }
        #expect(size.height >= needed - 1, "table \(size.height) pt tall, rows need \(needed) pt")
    }
}
