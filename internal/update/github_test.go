package update

import "testing"

func gh(tag string, pre bool, assets ...string) GitHubRelease {
	if assets == nil {
		assets = []string{BinaryAsset, LauncherAsset, ManifestAsset, SignatureAsset}
	}
	r := GitHubRelease{Tag: tag, Prerelease: pre, HTMLURL: "https://github.com/devXpro/backpocket/releases/tag/" + tag}
	for _, a := range assets {
		r.Assets = append(r.Assets, Asset{Name: a, Size: 1, URL: "https://github.com/devXpro/backpocket/releases/download/" + tag + "/" + a})
	}
	return r
}

func TestPickByChannel(t *testing.T) {
	// GitHub lists the newest first by date: a stable hotfix can come out after a beta.
	list := []GitHubRelease{
		gh("v1.0.2", false),                      // a hotfix, published last
		gh("v1.1.0-beta.2", true),                // the newest beta
		{Tag: "v9.9.9", Draft: true},             // a draft: never
		gh("v1.2.0", false, BinaryAsset),         // incomplete: no manifest
		gh("homenet-deployed-2026-12-23", false), // a tag that is not a version
		gh("v1.1.0-beta.1", true),
		gh("v1.0.1", false),
		gh("v1.0.10", false, BinaryAsset, LauncherAsset, ManifestAsset), // no signature
	}
	for channel, want := range map[string]string{Stable: "1.0.2", Beta: "1.1.0-beta.2"} {
		r, v, ok := Pick(list, channel)
		if !ok || v.String() != want || r.Tag != "v"+want {
			t.Errorf("%s: %v %v, want %s", channel, ok, v, want)
		}
	}
	// A stable release newer than every beta wins on beta too.
	r, v, _ := Pick(append(list, gh("v1.1.0", false)), Beta)
	if v.String() != "1.1.0" || r.Prerelease {
		t.Errorf("beta after the stable 1.1.0: %v", v)
	}
	if _, _, ok := Pick([]GitHubRelease{gh("v1.0.0-beta.1", true)}, Stable); ok {
		t.Error("stable must not pick a pre-release")
	}
	if _, _, ok := Pick(nil, Beta); ok {
		t.Error("an empty list has nothing")
	}
}
