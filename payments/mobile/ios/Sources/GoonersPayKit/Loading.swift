#if canImport(FoundationNetworking)
import Foundation
import FoundationNetworking

/// Foundation on Linux, where only the kit's tests run, does not cope with a request that is canceled
/// at the moment its answer comes: data(for:) waits for ever, and a data task crashes. So nothing is
/// canceled here. Who waited hears of it at once, and the request ends by itself.
extension URLSession {
    func data(for request: URLRequest) async throws -> (Data, URLResponse) {
        let answer = Answer()
        return try await withTaskCancellationHandler {
            try await withCheckedThrowingContinuation { c in
                answer.awaited(by: c)
                dataTask(with: request) { data, response, error in
                    if let response, error == nil { answer.came(.success((data ?? Data(), response))) } else { answer.came(.failure(error ?? URLError(.badServerResponse))) }
                }.resume()
            }
        } onCancel: { answer.came(.failure(URLError(.cancelled))) }
    }
}

/// The first thing that is known of a request; what comes after it is dropped.
private final class Answer: @unchecked Sendable {
    typealias Outcome = Result<(Data, URLResponse), Error>
    private let lock = NSLock()
    private var outcome: Outcome?
    private var waiting: CheckedContinuation<(Data, URLResponse), Error>?

    func awaited(by c: CheckedContinuation<(Data, URLResponse), Error>) {
        let known = lock.withLock {
            if outcome == nil { waiting = c }
            return outcome
        }
        if let known { c.resume(with: known) }
    }

    func came(_ o: Outcome) {
        let c: CheckedContinuation<(Data, URLResponse), Error>? = lock.withLock {
            guard outcome == nil else { return nil }
            outcome = o
            defer { waiting = nil }
            return waiting
        }
        c?.resume(with: o)
    }
}
#endif
