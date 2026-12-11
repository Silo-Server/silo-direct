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
final class HeaderLoader: NSObject, AVAssetResourceLoaderDelegate, @unchecked Sendable {
    private static let scheme = "silo-media"
    private let headers: [String: String]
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
        guard let custom = Self.assetURL(for: url) else { return nil }
        let asset = AVURLAsset(url: custom)
        asset.resourceLoader.setDelegate(self, queue: queue)
        return asset
    }

    func resourceLoader(_ resourceLoader: AVAssetResourceLoader, shouldWaitForLoadingOfRequestedResource loadingRequest: AVAssetResourceLoadingRequest) -> Bool {
        guard let url = loadingRequest.request.url, url.scheme == Self.scheme, var parts = URLComponents(url: url, resolvingAgainstBaseURL: false) else {
            return false
        }
        parts.scheme = "http"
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
        case "m3u8": return UTType.m3uPlaylist.identifier
        case "ts": return UTType.mpeg2TransportStream.identifier
        case "mp4": return UTType.mpeg4Movie.identifier
        default: return mimeType.flatMap { UTType(mimeType: $0)?.identifier }
        }
    }
}
