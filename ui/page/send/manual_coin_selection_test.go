package send

import (
	"runtime"
	"testing"
	"time"

	"github.com/monetarium/skarb-wallet/app"
	"github.com/monetarium/skarb-wallet/libwallet"
	sharedW "github.com/monetarium/skarb-wallet/libwallet/assets/wallet"
	libutils "github.com/monetarium/skarb-wallet/libwallet/utils"
	"github.com/monetarium/skarb-wallet/ui/assets"
	"github.com/monetarium/skarb-wallet/ui/cryptomaterial"
	"github.com/monetarium/skarb-wallet/ui/load"
	"github.com/monetarium/skarb-wallet/ui/page/components"
)

// sizeWallet reports the address each size is computed for; any call not
// listed here panics.
type sizeWallet struct {
	sharedW.Asset
	sized chan string
}

func (w sizeWallet) GetAssetType() libutils.AssetType { return libutils.DCRWalletAsset }
func (w sizeWallet) IsAddressValid(string) bool       { return true }
func (w sizeWallet) GetAccountsRaw() (*sharedW.Accounts, error) {
	return &sharedW.Accounts{}, nil
}
func (w sizeWallet) UnspentOutputs(int32) ([]*sharedW.UnspentOutput, error) { return nil, nil }
func (w sizeWallet) ComputeTxSizeEstimation(address string, _ []*sharedW.UnspentOutput) (int, error) {
	w.sized <- address
	return 0, nil
}

// TestCoinSelectionAddress: the coin selection page computes each size for the
// address it was opened with, whatever happens to the send page's field.
func TestCoinSelectionAddress(t *testing.T) {
	// One thread: the goroutine starts only after the field has changed.
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
	l := &load.Load{
		AppInfo: &load.AppInfo{AssetsManager: &libwallet.AssetsManager{Assets: new(libwallet.Assets)}},
		Theme:   cryptomaterial.NewTheme(assets.FontCollection(), assets.DecredIcons, false),
	}
	w := sizeWallet{sized: make(chan string, 10)}
	rp := newRecipient(l, w, nil, 0, nil)
	rp.sendDestination.walletDropdown.Setup(w)
	address := rp.sendDestination.destinationAddressEditor.Editor
	address.SetText("typed")
	pg := NewManualCoinSelectionPage(l, &Page{
		selectedWallet:  w,
		recipients:      []*recipient{rp},
		accountDropdown: components.NewAccountDropdown(l).Setup(w, &sharedW.Account{}),
	})
	pg.OnAttachedToNavigator(app.NewSimpleWindowNavigator(func() {}))
	pg.OnNavigatedTo()
	defer pg.OnNavigatedFrom()
	address.SetText("changed")
	for range 2 { // as the page is made and as its coins are loaded
		select {
		case got := <-w.sized:
			if got != "typed" {
				t.Errorf("size computed for the address %q, want %q", got, "typed")
			}
		case <-time.After(10 * time.Second):
			t.Fatal("no size computed")
		}
	}
}
