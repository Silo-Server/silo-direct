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

Silo Direct is licensed under `BSD-3-Clause`, the license of shunpike. See [LICENSE](LICENSE).

The XCFramework and the AAR each link the Go runtime and the Go modules Silo Direct builds on, so an app that ships them redistributes those too. [THIRD_PARTY_NOTICES.txt](THIRD_PARTY_NOTICES.txt) holds their licenses. `scripts/third-party-notices.sh` writes it from the package graph of each binary, and CI fails when it no longer matches go.mod.

The response fixtures in [testdata/protocol_v3](testdata/protocol_v3) are copied from silo-server and stay under that repository's license, `AGPL-3.0-or-later`. Only tests read them; no build of the bundle contains them.

The Silo name, logo and wordmark are trademarks of Silo Media L.L.C. and this license does not cover them. See the [trademark policy](https://github.com/Silo-Server/siloserver.org/blob/main/TRADEMARK.md).
