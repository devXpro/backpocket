package update

// TrustedKeys are the ed25519 public keys (base64) whose signature on a
// release manifest this build accepts. The first one signs new releases. After
// a rotation the old key stays here for a few releases, so routers that have
// not updated yet can still verify the release that brings the new key
// (RELEASING.md).
//
// PlaceholderKey is a key nobody holds the private half of: a build that
// still carries it verifies no update at all. scripts/release.sh refuses to
// publish while the release key is not in this list.
var TrustedKeys = []string{
	ReleaseKey,
}

// ReleaseKey signs Backpocket's releases since 1.0 (generated 2026-12-23).
const ReleaseKey = "ZqIWoXYcrykN5vmooGaVb+RQXjcfcQNTkbUfzIFfdH0="

// PlaceholderKey stood in for the release key until it was generated; no build trusts it anymore.
const PlaceholderKey = "NwQc8vzRw7k7j+YxLC0jSNQjx62WCjjcyo4zlGn6pkM="
