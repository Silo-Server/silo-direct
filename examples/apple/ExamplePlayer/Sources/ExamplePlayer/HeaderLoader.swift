import AVFoundation
import Foundation
import UniformTypeIdentifiers

/// Gives an AVPlayer asset the app's own request headers, through AVFoundation's documented route: an
/// `AVAssetResourceLoaderDelegate`.
///
/// AVFoundation sends no header of the app's on its own. (`AVURLAssetHTTPHeaderFieldsKey` is not a supported API; Apple's
/// engineers say so on the developer forums.) The route is a custom URL scheme: AVFoundation cannot open it itself, so it asks
/// the loader for every playlist, segment and file range, and the loader fetches each over HTTP with the headers added. A
/// relative URL inside a playlist keeps the custom scheme, so the whole HLS tree goes through the loader.
///
/// The example's media is small, so the loader fetches each resource whole and answers the byte range asked for from it. A real
/// app that plays large files forwards the range as a `Range` header instead.
///
/// HLS is different for media segments. AVFoundation needs to load segments itself (to adapt the bit rate), so it rejects data
/// for a segment of a custom scheme with CoreMediaErrorDomain -12881 ("custom url not redirect") and accepts only a redirect to an
/// HTTP URL (Apple's header AVAssetResourceLoader.h; an Apple systems engineer in forum thread 113063). So for an HLS asset the
/// loader serves the playlists as data, and answers each segment with a redirect to its real URL whose request carries the headers.
final class HeaderLoader: NSObject, AVAssetResourceLoaderDelegate, @unchecked Sendable {
    private static let scheme = "silo-media"
    private let headers: [String: String]
    // The scheme the asset's URL had: http for a gateway plan's loopback URL, https for the server's own origin. Every URL the
    // loader is asked for, relative playlist entries included, carries the custom scheme and gets this one back. Set once, before
    // the delegate is installed.
    private var realScheme = "http"
    // True for an HLS asset (its URL names a playlist): its media segments are answered with a redirect, not with data.
    private var redirectsSegments = false
    private let session = URLSession(configuration: .ephemeral)
    let queue = DispatchQueue(label: "org.siloserver.example.header-loader")
    private let traceLock = NSLock()
    private var traceLines: [String] = []

    /// What the loader fetched and what each fetch answered, for the error of a player that failed.
    var trace: String {
        traceLock.lock()
        defer { traceLock.unlock() }
        return traceLines.suffix(12).joined(separator: "; ")
    }

    private func note(_ line: String) {
        traceLock.lock()
        traceLines.append(line)
        traceLock.unlock()
    }

    init(headers: [String: String]) { self.headers = headers }

    /// The asset's URL for `url`: the same address under the custom scheme.
    static func assetURL(for url: URL) -> URL? {
        guard var parts = URLComponents(url: url, resolvingAgainstBaseURL: false) else { return nil }
        parts.scheme = scheme
        return parts.url
    }

    /// An asset that loads through this loader.
    func asset(for url: URL) -> AVURLAsset? {
        guard let custom = Self.assetURL(for: url), let real = url.scheme else { return nil }
        realScheme = real
        redirectsSegments = url.pathExtension == "m3u8"
        let asset = AVURLAsset(url: custom)
        asset.resourceLoader.setDelegate(self, queue: queue)
        return asset
    }

    func resourceLoader(_ resourceLoader: AVAssetResourceLoader, shouldWaitForLoadingOfRequestedResource loadingRequest: AVAssetResourceLoadingRequest) -> Bool {
        guard let url = loadingRequest.request.url, url.scheme == Self.scheme, var parts = URLComponents(url: url, resolvingAgainstBaseURL: false) else {
            return false
        }
        parts.scheme = realScheme
        guard let target = parts.url else { return false }
        var request = URLRequest(url: target)
        for (name, value) in headers { request.setValue(value, forHTTPHeaderField: name) }
        if redirectsSegments, target.pathExtension != "m3u8" {
            // A media segment: AVFoundation fetches it itself, from the redirect's request.
            guard let response = HTTPURLResponse(url: target, statusCode: 302, httpVersion: nil, headerFields: nil) else { return false }
            note("\(target.path): redirected with \(headers.count) headers")
            loadingRequest.redirect = request
            loadingRequest.response = response
            loadingRequest.finishLoading()
            return true
        }
        let name = target.path
        let asked = loadingRequest.dataRequest.map { "offset \($0.requestedOffset) length \($0.requestedLength)" } ?? "info only"
        session.dataTask(with: request) { data, response, error in
            if let error {
                self.note("\(name): \(error.localizedDescription)")
                loadingRequest.finishLoading(with: error)
                return
            }
            guard let http = response as? HTTPURLResponse, (200...299).contains(http.statusCode), let data else {
                self.note("\(name): bad response \((response as? HTTPURLResponse)?.statusCode ?? 0)")
                loadingRequest.finishLoading(with: URLError(.badServerResponse))
                return
            }
            self.note("\(name): \(http.statusCode) \(data.count) bytes, \(http.mimeType ?? "no type"), asked \(asked)")
            if let info = loadingRequest.contentInformationRequest {
                info.contentType = Self.contentType(of: target, mimeType: http.mimeType)
                info.contentLength = Int64(data.count)
                info.isByteRangeAccessSupported = true
            }
            if let wanted = loadingRequest.dataRequest {
                let start = min(Int(wanted.requestedOffset), data.count)
                let end = wanted.requestsAllDataToEndOfResource ? data.count : min(start + wanted.requestedLength, data.count)
                wanted.respond(with: data.subdata(in: start..<end))
            }
            loadingRequest.finishLoading()
        }.resume()
        return true
    }

    private static func contentType(of url: URL, mimeType: String?) -> String? {
        switch url.pathExtension {
        case "m3u8": return UTType.m3uPlaylist.identifier
        case "ts": return UTType.mpeg2TransportStream.identifier
        case "mp4": return UTType.mpeg4Movie.identifier
        default: return mimeType.flatMap { UTType(mimeType: $0)?.identifier }
        }
    }
}
