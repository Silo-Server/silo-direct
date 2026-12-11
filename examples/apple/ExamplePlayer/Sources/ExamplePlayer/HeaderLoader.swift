import AVFoundation
import Foundation
import UniformTypeIdentifiers

/// Gives a progressive AVPlayer asset the app's own request headers, through AVFoundation's documented route: an
/// `AVAssetResourceLoaderDelegate`.
///
/// AVFoundation sends no header of the app's on its own. The route is a custom URL scheme: AVFoundation cannot open it itself, so
/// it asks the loader for each file range, and the loader fetches it over HTTP with the headers added.
///
/// Not for HLS. AVFoundation fetches HLS media segments itself and takes nothing from a loader for them but a redirect, which
/// carries no header, so an HLS asset gets its headers from `AVURLAssetHTTPHeaderFieldsKey` instead (Integration.swift, `play`).
///
/// The example's media is small, so the loader fetches each resource whole and answers the byte range asked for from it. A real
/// app that plays large files forwards the range as a `Range` header instead.
final class HeaderLoader: NSObject, AVAssetResourceLoaderDelegate, @unchecked Sendable {
    private static let scheme = "silo-media"
    private let headers: [String: String]
    // The scheme the asset's URL had: http for a gateway plan's loopback URL, https for the server's own origin. The URL the loader
    // is asked for carries the custom scheme and gets this one back. Set once, before the delegate is installed.
    private var realScheme = "http"
    private let session = URLSession(configuration: .ephemeral)
    let queue = DispatchQueue(label: "org.siloserver.example.header-loader")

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
        session.dataTask(with: request) { data, response, error in
            if let error {
                loadingRequest.finishLoading(with: error)
                return
            }
            guard let http = response as? HTTPURLResponse, (200...299).contains(http.statusCode), let data else {
                loadingRequest.finishLoading(with: URLError(.badServerResponse))
                return
            }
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
        case "mp4": return UTType.mpeg4Movie.identifier
        default: return mimeType.flatMap { UTType(mimeType: $0)?.identifier }
        }
    }
}
