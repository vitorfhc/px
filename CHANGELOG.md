# Changelog

## [0.4.2](https://github.com/vitorfhc/px/compare/v0.4.1...v0.4.2) (2027-01-02)


### Performance Improvements

* find what loads a mirrored file in one pass over its host ([89f94b3](https://github.com/vitorfhc/px/commit/89f94b3e701e274c59082fb2fb80fbd54627c655))
* list hosts and search bodies in seconds, and end dropped px ui searches ([65dc229](https://github.com/vitorfhc/px/commit/65dc22985a1c263c3dbd3f875aa7fa30790e930f))
* pack the mirror's git objects in the background ([c833341](https://github.com/vitorfhc/px/commit/c833341959775455dc1b53f38b92124b4c1b896f))

## [0.4.1](https://github.com/vitorfhc/px/compare/v0.4.0...v0.4.1) (2027-01-02)


### Performance Improvements

* end a response without waiting for the drive's cache ([6a14771](https://github.com/vitorfhc/px/commit/6a14771772e6db8920fd0ca5a587342c8b40e3ac))
* open a big store without reading every row ([701e923](https://github.com/vitorfhc/px/commit/701e923dc4897ae5d3adfd3a9c6bb517e66a2567))
* read and write the mirror's git index once per commit ([168ae9a](https://github.com/vitorfhc/px/commit/168ae9a1e6b4dd5b6ed550bfc5d35ae5b58e1858))
* stop px ls from reading the whole store for a few rows ([1d90e56](https://github.com/vitorfhc/px/commit/1d90e563c421898d8c474ac763906b2ac2e2381b))

## [0.4.0](https://github.com/vitorfhc/px/compare/v0.3.4...v0.4.0) (2027-01-02)


### Features

* make px ps answer at once on a store of any size ([23d111e](https://github.com/vitorfhc/px/commit/23d111eb6c812d230243aff0057312c544a88616))

## [0.3.4](https://github.com/vitorfhc/px/compare/v0.3.3...v0.3.4) (2026-12-31)


### Bug Fixes

* don't warn that px doesn't serve the extension when it does ([87b1c28](https://github.com/vitorfhc/px/commit/87b1c28458395fcce34e033d4e14cc36692dc9d3))
* keep a host regex fast whatever the store's statistics say ([35eb750](https://github.com/vitorfhc/px/commit/35eb75028b698bb56c1209ab7624a5b437e138ad))

## [0.3.3](https://github.com/vitorfhc/px/compare/v0.3.2...v0.3.3) (2026-12-31)


### Bug Fixes

* make px start wait while px opens a big store ([1fddb1b](https://github.com/vitorfhc/px/commit/1fddb1b4e24e5ec9ef3eba9f49ff229b40d880bc))

## [0.3.2](https://github.com/vitorfhc/px/compare/v0.3.1...v0.3.2) (2026-12-31)


### Bug Fixes

* stop reading the whole store every 30 s and holding up commits ([a4c6d5b](https://github.com/vitorfhc/px/commit/a4c6d5bc4a92b729ff2327822e5d87e7897ec0ae))

## [0.3.1](https://github.com/vitorfhc/px/compare/v0.3.0...v0.3.1) (2026-12-26)


### Bug Fixes

* correct 24 bugs found in a review of the whole code base ([99501c6](https://github.com/vitorfhc/px/commit/99501c62b66c1db75b3dee00745c2867d89ca2bd))

## [0.3.0](https://github.com/vitorfhc/px/compare/v0.2.1...v0.3.0) (2026-12-24)


### Features

* read and change the Chrome extension's settings with px ext ([dc28ae4](https://github.com/vitorfhc/px/commit/dc28ae4b8309165461340ea23be9a8b114ae8d02))

## [0.2.1](https://github.com/vitorfhc/px/compare/v0.2.0...v0.2.1) (2026-12-22)


### Bug Fixes

* don't resend a POST once px has begun to read its body ([69e4684](https://github.com/vitorfhc/px/commit/69e468432b9491ba528ef076f06da4433587605a))
* don't use a handshake connection that waited over 2 s ([e557029](https://github.com/vitorfhc/px/commit/e557029358aa048a02d1c05a8c019bef7d871e12))

## [0.2.0](https://github.com/vitorfhc/px/compare/v0.1.0...v0.2.0) (2026-12-21)


### Features

* add px update, and tell agents once a day when a newer px exists ([5c44f61](https://github.com/vitorfhc/px/commit/5c44f616de4ba537f090d521daba73479f3368c8))


### Bug Fixes

* **cli:** print false from px env on flag errors; accept a relative PX_HOME ([2d5c7d8](https://github.com/vitorfhc/px/commit/2d5c7d8a1dbd54454d931f889c4a655b4d2ec249))
* correct the review's findings in the proxy, store, CLI, mirror and UI ([2d5c7d8](https://github.com/vitorfhc/px/commit/2d5c7d8a1dbd54454d931f889c4a655b4d2ec249))
* **curl:** replay bodies, targets and Content-Length as recorded ([2d5c7d8](https://github.com/vitorfhc/px/commit/2d5c7d8a1dbd54454d931f889c4a655b4d2ec249))
* **extension:** load the failed URL when px is down ([2d5c7d8](https://github.com/vitorfhc/px/commit/2d5c7d8a1dbd54454d931f889c4a655b4d2ec249))
* **mirror:** keep one refused path from blocking a commit ([2d5c7d8](https://github.com/vitorfhc/px/commit/2d5c7d8a1dbd54454d931f889c4a655b4d2ec249))
* **mirror:** never commit a user's repo or overwrite their README ([2d5c7d8](https://github.com/vitorfhc/px/commit/2d5c7d8a1dbd54454d931f889c4a655b4d2ec249))
* **proxy:** forward targets, Expect, 1xx and trailers as sent ([2d5c7d8](https://github.com/vitorfhc/px/commit/2d5c7d8a1dbd54454d931f889c4a655b4d2ec249))
* **proxy:** record failed requests' bodies and recover stale or dead tunnels ([2d5c7d8](https://github.com/vitorfhc/px/commit/2d5c7d8a1dbd54454d931f889c4a655b4d2ec249))
* **show:** write the stored bytes when a body doesn't decode ([2d5c7d8](https://github.com/vitorfhc/px/commit/2d5c7d8a1dbd54454d931f889c4a655b4d2ec249))
* **store:** stop px ui crashing on regex filters; never reuse ids after prune ([2d5c7d8](https://github.com/vitorfhc/px/commit/2d5c7d8a1dbd54454d931f889c4a655b4d2ec249))
* **ui:** keep hostile bodies from freezing the page ([2d5c7d8](https://github.com/vitorfhc/px/commit/2d5c7d8a1dbd54454d931f889c4a655b4d2ec249))
* **ui:** send the px ui token in a header, not a cookie every 127.0.0.1 port got ([2d5c7d8](https://github.com/vitorfhc/px/commit/2d5c7d8a1dbd54454d931f889c4a655b4d2ec249))
* write latest.json atomically, validate the release tag, time-box update --check ([9421a56](https://github.com/vitorfhc/px/commit/9421a566a8bfe311c90dd4fcf295e05bb7b3673d))

## [0.1.0](https://github.com/vitorfhc/px/compare/v0.0.1...v0.1.0) (2026-12-21)


### Features

* install with go install github.com/vitorfhc/px/cmd/px@latest ([b8da7e5](https://github.com/vitorfhc/px/commit/b8da7e5a7a1b6c01b76caeb25cc68810b35b7178))
