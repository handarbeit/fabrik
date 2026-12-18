package plugin

// KnownEmbeddedVersions is the list of all plugin fingerprints ever legitimately
// written to .installed-version by a release binary. A fingerprint appears here
// only when it was computed from embedded content at release time.
//
// The list grows by one entry when the embedded plugin fingerprint changes between
// releases (via scripts/cut-release.sh; releases without plugin changes reuse the
// same hash and add no new entry). It is
// used by CheckPluginState to distinguish a legitimate installedVer (always an
// embedded hash) from one written by the buggy v0.0.64 migration (a customised
// disk hash that is not any known embedded hash).
//
// Historical bootstrapping:
//
//	v0.0.64–v0.0.65: 80638a6ed85feb0e1b1516886e13cc3c803eea4ebcf77a24d537a9c977ea4ef0
//	v0.0.66–current: 72e9c60393cc1c0015c6823fde643b83da246b13585cf17604c6c8636b77aefc
var KnownEmbeddedVersions = []string{
	"80638a6ed85feb0e1b1516886e13cc3c803eea4ebcf77a24d537a9c977ea4ef0", // v0.0.64–v0.0.65
	"72e9c60393cc1c0015c6823fde643b83da246b13585cf17604c6c8636b77aefc", // v0.0.66–current
	"5ae111702183b79c8a65b73df120d0f84e4fb84e5fcc225706adf169db5d74cd", // v0.0.68
	"e8184ed9a28deb5199c8e3e20bca8c645969a503393080871b52c1168ad64eb2", // v0.0.69
	"abada32a31455ffe95cc222ca5cd40286b55c7580253e1c2c59c4e902c69c5b8", // v0.0.70
	"68d43ba01c4fdd8dad52d37000df4b52fb43cdbfcc8b9065949ff4683341a4c2", // v0.0.76
	"ad8659bb7559f437bd0bbd6d369e2f4ec21d8988848287085388d24380f6c509", // v0.0.77
	"1874111d5e0f5a786f992372560bc506c2eae690ce49dd0a35e150f1a97c0abd", // v0.0.78
	"bea6eb4ac4d755eacb42a8f9782a9d7b76a3d79094f3e7d9b6ae632764f70b0c", // v0.0.79
	"a397186c44776d3f567ccc98fe5876bc5508e23a9211854157ffff303e301020", // v0.0.80
	"6313e5e4ba8c390c1d80e660b8d9322877bc58c186452b38b920aa833369b547", // v0.0.81
	"10050466de21c890995404641d82c86b4ae2a3027dd5fa76a1d30c2b1efc17aa", // v0.0.82
	"6d2cdc3b00be1a07143c1ae309b16782a46ccf6b67c3643d8379f8c8ab5c2670", // v0.0.83
	"4972b95197cbfdea9976f88e14a42d6cbd075b373433a0c92aa375ed5ba39964", // v0.0.84
	"6e202baad630ef070f17594d784cec656088a80cee70d6c0da2dbc0d260b364d", // v0.0.86
	"c4ba460ec99da0e819c36aa6b1579544acd55f461957b93307065b007936db9d", // v0.0.88
	"bd68f8f4ac00c6dd029a206842e4925a2b0401b22313b2c6997f613bdd911f61", // v0.0.89
	"23133930d8ab84398e8b99f3b19490b1fc3363f3a17376ab7fa65fb5b6fe869b", // v0.0.91
	"908e6bdb651938cd27be4c387e9c7bfdb512679cb345e3348e67a8e1781d9ef3", // v0.0.95
}

// VersionsBehind reports how many known-embedded releases separate installedVer
// from embeddedVer, using KnownEmbeddedVersions' chronological-append order. It
// delegates to versionsBehind for testability.
//
// ok is false when installedVer is not found in KnownEmbeddedVersions (a dev
// build's fingerprint, or a baseline predating KnownEmbeddedVersions tracking)
// — callers should omit the ordinal count entirely in that case rather than
// fabricate one (see issue #1787, R2).
func VersionsBehind(installedVer, embeddedVer string) (n int, ok bool) {
	return versionsBehind(installedVer, embeddedVer, KnownEmbeddedVersions)
}

// versionsBehind is the testable core of VersionsBehind. installedVer's index
// in knownVersions is the "installed" position; embeddedVer's index, if found,
// is the "current" position — otherwise the running binary is newer than every
// known entry (a dev build, or a release between cut-release.sh runs), so
// len(knownVersions) is used as the current position instead.
func versionsBehind(installedVer, embeddedVer string, knownVersions []string) (n int, ok bool) {
	installedIdx := indexOf(installedVer, knownVersions)
	if installedIdx < 0 {
		return 0, false
	}
	currentIdx := indexOf(embeddedVer, knownVersions)
	if currentIdx < 0 {
		currentIdx = len(knownVersions)
	}
	behind := currentIdx - installedIdx
	if behind < 0 {
		behind = 0
	}
	return behind, true
}

// indexOf returns the index of hash in knownVersions, or -1 if not found.
func indexOf(hash string, knownVersions []string) int {
	for i, v := range knownVersions {
		if v == hash {
			return i
		}
	}
	return -1
}
