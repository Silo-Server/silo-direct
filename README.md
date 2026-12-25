# Silo Direct

Silo Direct carries Silo media over a Direct connection from a phone, tablet or TV. It ships as one Android AAR and one Apple XCFramework. Inside each is a Go library: the Silo adapter in this repository, over the generic `device` package of [shunpike](https://github.com/darthShadow/shunpike).

## Integrate It

Start with the [client contract, version 2](contract/v2.md). It lists what an app does, in order, from declaring the platform floors to signing out. Every JSON shape it names is defined in [contract/v2.schema.json](contract/v2.schema.json).

Silo's [Direct Connections API](https://github.com/Silo-Server/silo-server/blob/main/docs/direct-connections-api.md) is the wire contract the bundle meets. The contract adds the app-side rules on top of it.

On an unmetered network, an automatic Direct stream that runs below what its video needs makes the bundle check the regular path, and it asks the app to move there when that path is fast enough. The server has to offer a speed test. Apps have no switch for this.

## Example Apps

Each example is one bare player screen. It builds from the same artifact an app would use and walks the contract in order.

- [examples/android](examples/android): Android, with Media3.
- [examples/apple](examples/apple): Apple, with native-HLS `AVPlayer`.

## Releases

Each [release](https://github.com/Silo-Server/silo-direct/releases) publishes the bundle for both platforms, built and checked on GitHub's runners. Its notes say how an app takes it:

- Apple: Swift Package Manager resolves this repository by URL and version. The release tag's commit adds a `Package.swift` at the root that names the release's XCFramework zip by URL and checksum.
- Android: Gradle resolves `org.siloserver:direct-android` from the release's files, with no credentials. Its one dependency, `kotlinx-coroutines-core`, comes from Maven Central as usual.

The [Release workflow](.github/workflows/release.yml) makes one. Run it on main as a dry run first, which builds and checks everything and publishes nothing, then with `publish`:

```sh
gh workflow run release.yml -f version=X.Y.Z
gh workflow run release.yml -f version=X.Y.Z -f publish=true
```

## One Go Library per App

An app can carry one Go library. The bundle brings its own Go runtime, so an app that already ships another Go library cannot add this one as it stands. Step 1 of the contract says why.

## License

Silo Direct is licensed under `BSD-3-Clause`, the license of shunpike. See [LICENSE](LICENSE).

The XCFramework and the AAR each link the Go runtime and the Go modules Silo Direct builds on, so an app that ships them redistributes those too. [THIRD_PARTY_NOTICES.txt](THIRD_PARTY_NOTICES.txt) holds their licenses. `scripts/third-party-notices.sh` writes it from the package graph of each binary, and CI fails when it no longer matches go.mod.

The response fixtures in [testdata/protocol_v3](testdata/protocol_v3) are copied from silo-server and stay under that repository's license, `AGPL-3.0-or-later`. Only tests read them; no build of the bundle contains them.

The Silo name, logo and wordmark are trademarks of Silo Media L.L.C. and this license does not cover them. See the [trademark policy](https://github.com/Silo-Server/siloserver.org/blob/main/TRADEMARK.md).
