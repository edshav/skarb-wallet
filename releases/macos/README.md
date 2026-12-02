# Skarb Wallet for macOS

Download: [Skarb Wallet 0.1.8](https://github.com/monetarium/skarb-wallet/releases/download/v0.1.8/Skarb-Wallet-0.1.8.dmg)

Universal binary (Apple Silicon + Intel).

[SHA-256 checksums](https://github.com/monetarium/skarb-wallet/releases/download/v0.1.8/SHA256SUMS-0.1.8.txt).

## Install

1. Open `Skarb-Wallet-0.1.8.dmg`.
2. Drag **Skarb Wallet** into `/Applications`.
3. First launch: right-click → **Open**. Confirm Open in the dialog.

The app is not signed with an Apple Developer ID. Gatekeeper may warn on first open.

If macOS says the app is damaged:

```bash
xattr -cr "/Applications/Skarb Wallet.app"
```

That removes the quarantine flag added on download.
