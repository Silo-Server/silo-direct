# Silo Direct

Silo Direct carries Silo media over a Direct connection from a phone, tablet or TV. It ships as one Android AAR and one Apple XCFramework. Inside each is a Go library: the Silo adapter in this repository, over the generic `device` package of [shunpike](https://github.com/darthShadow/shunpike).

## Integrate It

Start with the [client contract, version 1](contract/v1.md). It lists what an app does, in order, from declaring the platform floors to signing out. Every JSON shape it names is defined in [contract/v1.schema.json](contract/v1.schema.json).

Silo's [Direct Connections API](https://github.com/Silo-Server/silo-server/blob/main/docs/direct-connections-api.md) is the wire contract the bundle meets. The contract adds the app-side rules on top of it.

## Example Apps

Each example is one bare player screen. It builds from the same artifact an app would use and walks the contract in order.

- [examples/android](examples/android): Android, with Media3.
- [examples/apple](examples/apple): Apple, with native-HLS `AVPlayer`.

## One Go Library per App

An app can carry one Go library. The bundle brings its own Go runtime, so an app that already ships another Go library cannot add this one as it stands. Step 1 of the contract says why.

## License

Silo Direct is licensed under `AGPL-3.0-or-later`, with the two additional permissions the Silo apps that carry it use. One allows distribution through app stores such as the Apple App Store and TestFlight despite their signing, DRM and redistribution terms. The other allows combining it with platform SDKs. See [LICENSE](LICENSE), [APPSTORE-EXCEPTION.md](APPSTORE-EXCEPTION.md) and [PLATFORM-EXCEPTION.md](PLATFORM-EXCEPTION.md). [CONTRIBUTING.md](CONTRIBUTING.md) has the terms for contributions.

The Silo name, logo and wordmark are trademarks of Silo Media L.L.C. and are not covered by the AGPL. See the [trademark policy](https://github.com/Silo-Server/siloserver.org/blob/main/TRADEMARK.md).
