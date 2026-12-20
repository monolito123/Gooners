import XCTest
@testable import GoonersPayKit

final class SunlightTests: XCTestCase {
    func testFullBrightnessForTenSecondsSuggestsTheSunlightTheme() {
        var watch = BrightnessWatch()
        XCTAssertEqual((0...10).map { watch.update(brightness: 1, at: TimeInterval($0)) }, Array(repeating: false, count: 10) + [true])
        XCTAssertTrue(watch.update(brightness: 1, at: 11))
    }

    func testDimmingStartsOver() {
        var watch = BrightnessWatch()
        for t in 0...8 { _ = watch.update(brightness: 1, at: TimeInterval(t)) }
        XCTAssertFalse(watch.update(brightness: 0.8, at: 9))
        XCTAssertFalse(watch.update(brightness: 1, at: 10))
        XCTAssertFalse(watch.update(brightness: 1, at: 19.5))
        XCTAssertTrue(watch.update(brightness: 1, at: 20))
        XCTAssertFalse(watch.update(brightness: 0.5, at: 21))
    }
}
