import Foundation
import os

/// Transfers one file at a time to disk. A protocol so tests can block,
/// cut or corrupt a transfer.
nonisolated protocol LocalFileTransfer: Sendable {
    /// Downloads `url` to `destination`, which appears only when complete.
    /// Throws `LocalTransferInterruption` with resume data when it can be
    /// continued. `progress` receives the bytes on disk so far.
    func download(
        _ url: URL, expectedBytes: Int, resumeData: Data?, allowsCellular: Bool, destination: URL,
        progress: @escaping @Sendable (Int) -> Void
    ) async throws
}

nonisolated struct LocalTransferInterruption: Error {
    let resumeData: Data?
    let cancelled: Bool
    let underlying: any Error
}

/// Downloads model files with a session of its own: no cookies, no stored
/// credentials, no cache, and none of the app's API keys.
///
/// It is a foreground session on purpose. iOS never asks a background
/// session's delegate about redirects, so an HTTPS-only redirect rule could
/// not be enforced there. A transfer cut by the app leaving the foreground
/// keeps its resume data and continues later.
nonisolated final class LocalModelDownloader: NSObject, LocalFileTransfer, URLSessionDownloadDelegate, @unchecked Sendable {
    private struct Transfer {
        let expectedBytes: Int
        let destination: URL
        let progress: @Sendable (Int) -> Void
        var continuation: CheckedContinuation<Void, any Error>?
        /// The reason this delegate stopped the transfer, reported instead
        /// of URLSession's plain "cancelled".
        var failure: LocalInstallError?
        var moved = false
    }

    private let transfers = OSAllocatedUnfairLock<[ObjectIdentifier: Transfer]>(uncheckedState: [:])
    private let makeConfiguration: @Sendable () -> URLSessionConfiguration
    /// One session per network choice. Resume data remembers the request it
    /// came from, so the limit must sit on the session: turning cellular
    /// off then also applies to a download that began with it on.
    private let sessions = OSAllocatedUnfairLock<[Bool: URLSession]>(uncheckedState: [:])

    private func session(allowsCellular: Bool) -> URLSession {
        sessions.withLockUnchecked {
            if let session = $0[allowsCellular] { return session }
            let configuration = makeConfiguration()
            configuration.allowsCellularAccess = allowsCellular
            configuration.allowsExpensiveNetworkAccess = allowsCellular
            let session = URLSession(configuration: configuration, delegate: self, delegateQueue: nil)
            $0[allowsCellular] = session
            return session
        }
    }

    init(protocolClasses: [AnyClass]? = nil) {
        makeConfiguration = {
            let configuration = URLSessionConfiguration.ephemeral
            configuration.httpCookieStorage = nil
            configuration.httpShouldSetCookies = false
            configuration.urlCredentialStorage = nil
            configuration.urlCache = nil
            configuration.requestCachePolicy = .reloadIgnoringLocalCacheData
            configuration.httpMaximumConnectionsPerHost = 1
            configuration.timeoutIntervalForRequest = 60
            configuration.timeoutIntervalForResource = 24 * 60 * 60
            if let protocolClasses { configuration.protocolClasses = protocolClasses }
            return configuration
        }
    }

    func download(
        _ url: URL, expectedBytes: Int, resumeData: Data?, allowsCellular: Bool, destination: URL,
        progress: @escaping @Sendable (Int) -> Void
    ) async throws {
        guard url.scheme == "https" else { throw LocalInstallError.unsafeRedirect }
        try Task.checkCancellation()
        let session = session(allowsCellular: allowsCellular)
        let task: URLSessionDownloadTask
        if let resumeData {
            task = session.downloadTask(withResumeData: resumeData)
        } else {
            var request = URLRequest(url: url)
            request.allowsCellularAccess = allowsCellular
            request.allowsExpensiveNetworkAccess = allowsCellular
            request.httpShouldHandleCookies = false
            task = session.downloadTask(with: request)
        }
        try await withTaskCancellationHandler {
            try await withCheckedThrowingContinuation { continuation in
                transfers.withLockUnchecked {
                    $0[ObjectIdentifier(task)] = Transfer(expectedBytes: expectedBytes, destination: destination, progress: progress, continuation: continuation)
                }
                task.resume()
                // A cancellation that came before the entry existed was
                // ignored below; it is delivered here instead.
                if Task.isCancelled { task.cancel(byProducingResumeData: { _ in }) }
            }
        } onCancel: {
            // The resume data arrives with the completion error. Cancelling
            // before the entry exists would lose that error, and with it
            // the only thing that ends this call.
            guard transfers.withLockUnchecked({ $0[ObjectIdentifier(task)] != nil }) else { return }
            task.cancel(byProducingResumeData: { _ in })
        }
    }

    private func stop(_ task: URLSessionTask, because failure: LocalInstallError) {
        transfers.withLockUnchecked { $0[ObjectIdentifier(task)]?.failure = failure }
        task.cancel()
    }

    // MARK: - URLSession

    func urlSession(
        _ session: URLSession, task: URLSessionTask, willPerformHTTPRedirection response: HTTPURLResponse,
        newRequest request: URLRequest, completionHandler: @escaping (URLRequest?) -> Void
    ) {
        guard request.url?.scheme?.lowercased() == "https" else {
            stop(task, because: .unsafeRedirect)
            return completionHandler(nil)
        }
        var next = request
        next.setValue(nil, forHTTPHeaderField: "Authorization")
        next.setValue(nil, forHTTPHeaderField: "Cookie")
        completionHandler(next)
    }

    /// Only normal certificate checks; a server asking for a password gets none.
    func urlSession(
        _ session: URLSession, task: URLSessionTask, didReceive challenge: URLAuthenticationChallenge,
        completionHandler: @escaping (URLSession.AuthChallengeDisposition, URLCredential?) -> Void
    ) {
        let isTrust = challenge.protectionSpace.authenticationMethod == NSURLAuthenticationMethodServerTrust
        completionHandler(isTrust ? .performDefaultHandling : .rejectProtectionSpace, nil)
    }

    func urlSession(
        _ session: URLSession, downloadTask: URLSessionDownloadTask, didWriteData bytesWritten: Int64,
        totalBytesWritten: Int64, totalBytesExpectedToWrite: Int64
    ) {
        guard let transfer = transfers.withLockUnchecked({ $0[ObjectIdentifier(downloadTask)] }) else { return }
        guard totalBytesWritten <= transfer.expectedBytes, totalBytesExpectedToWrite <= transfer.expectedBytes else {
            return stop(downloadTask, because: .tooLarge(transfer.destination.lastPathComponent))
        }
        transfer.progress(Int(totalBytesWritten))
    }

    /// iOS deletes `location` when this returns, so the file is checked and
    /// moved into staging here.
    func urlSession(_ session: URLSession, downloadTask: URLSessionDownloadTask, didFinishDownloadingTo location: URL) {
        guard let transfer = transfers.withLockUnchecked({ $0[ObjectIdentifier(downloadTask)] }) else { return }
        let failure: LocalInstallError?
        let status = (downloadTask.response as? HTTPURLResponse)?.statusCode ?? 0
        if status != 200 && status != 206 {
            failure = .badStatus(status)
        } else if LocalModelStore.regularSize(location) != transfer.expectedBytes {
            // Covers a resumed range that does not add up to the whole file.
            failure = .wrongSize(transfer.destination.lastPathComponent)
        } else {
            do {
                try? FileManager.default.removeItem(at: transfer.destination)
                try FileManager.default.moveItem(at: location, to: transfer.destination)
                try? FileManager.default.setAttributes([.protectionKey: FileProtectionType.completeUntilFirstUserAuthentication], ofItemAtPath: transfer.destination.path)
                failure = nil
            } catch {
                failure = .missingFile(transfer.destination.lastPathComponent)
            }
        }
        transfers.withLockUnchecked {
            $0[ObjectIdentifier(downloadTask)]?.failure = failure
            $0[ObjectIdentifier(downloadTask)]?.moved = failure == nil
        }
    }

    func urlSession(_ session: URLSession, task: URLSessionTask, didCompleteWithError error: (any Error)?) {
        guard let transfer = transfers.withLockUnchecked({ $0.removeValue(forKey: ObjectIdentifier(task)) }) else { return }
        if let failure = transfer.failure {
            transfer.continuation?.resume(throwing: failure)
        } else if transfer.moved {
            transfer.continuation?.resume()
        } else {
            let error = error ?? URLError(.badServerResponse)
            transfer.continuation?.resume(throwing: LocalTransferInterruption(
                resumeData: (error as NSError).userInfo[NSURLSessionDownloadTaskResumeData] as? Data,
                cancelled: (error as? URLError)?.code == .cancelled, underlying: error
            ))
        }
    }
}
