//go:build android || ios

package libwallet

// ActiveMatches lists none: a mobile build has no DEX client.
func (mgr *AssetsManager) ActiveMatches() []ActiveMatch { return nil }
