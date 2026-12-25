import AVKit
import SwiftUI

/// One screen: a player. On launch it runs the integration (Integration.swift), plays the stream the server planned, and
/// writes what it saw to Documents/example-result.json.
@main
struct ExamplePlayerApp: App {
    @StateObject private var screen = PlayerScreenModel()

    var body: some Scene {
        WindowGroup {
            Group {
                if let player = screen.player {
                    VideoPlayer(player: player)
                } else {
                    Text(screen.message)
                }
            }
            .task { await screen.run() }
        }
    }
}

@MainActor
final class PlayerScreenModel: ObservableObject {
    @Published var player: AVPlayer?
    @Published var message = "Starting"

    func run() async {
        guard let config = ExampleConfig.fromBundle() else {
            message = "No server configured: Info.plist needs ExampleBaseURL, ExampleToken, ExampleProfile and ExampleItem."
            return
        }
        let integration = Integration(config: config)
        // The player exists once the plan is playing; the result is written when the run ends.
        Task { @MainActor in
            for _ in 0..<600 {
                if let player = integration.player {
                    self.player = player
                    return
                }
                try? await Task.sleep(nanoseconds: 100_000_000)
            }
        }
        let result = await integration.run()
        message = result.error.isEmpty ? "Played" : result.error
        write(result)
    }

    private func write(_ result: ExampleResult) {
        let encoder = JSONEncoder()
        encoder.keyEncodingStrategy = .convertToSnakeCase
        guard let data = try? encoder.encode(result),
              let folder = FileManager.default.urls(for: .documentDirectory, in: .userDomainMask).first
        else { return }
        try? data.write(to: folder.appendingPathComponent("example-result.json"))
    }
}
