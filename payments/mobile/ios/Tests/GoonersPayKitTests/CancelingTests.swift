import Foundation
#if canImport(FoundationNetworking)
import FoundationNetworking
#endif
@testable import GoonersPayKit
import XCTest

/// Requests that are canceled at the moment their answer comes (Loading.swift).
final class CancelingTests: XCTestCase {
    /// Answers as soon as it is asked.
    private final class AtOnce: URLProtocol {
        override class func canInit(with request: URLRequest) -> Bool { true }
        override class func canonicalRequest(for request: URLRequest) -> URLRequest { request }
        override func startLoading() {
            if request.url!.path == "/lost" { return client!.urlProtocol(self, didFailWithError: URLError(.networkConnectionLost)) }
            client!.urlProtocol(self, didReceive: HTTPURLResponse(url: request.url!, statusCode: 200, httpVersion: "HTTP/1.1", headerFields: nil)!, cacheStoragePolicy: .notAllowed)
            client!.urlProtocol(self, didLoad: Data("{}".utf8))
            client!.urlProtocolDidFinishLoading(self)
        }
        override func stopLoading() {}
    }

    func testACanceledRequestAlwaysEnds() async throws {
        let c = URLSessionConfiguration.ephemeral
        c.protocolClasses = [AtOnce.self]
        let api = GoonersPayAPI(baseURL: "https://api.goonerspay.example", session: URLSession(configuration: c))
        for i in 0..<2_000 {
            let path = i % 2 == 0 ? "/answered" : "/lost"
            let task = Task { () -> Bool in
                do {
                    let _: JSONValue = try await api.send("GET", path, body: nil, headers: [:])
                    return true
                } catch { return false }
            }
            if i % 3 > 0 { try await Task.sleep(for: .microseconds(i % 200)) }
            task.cancel()
            let answered = await task.value
            if answered { XCTAssertEqual(path, "/answered") }
        }
    }
}
