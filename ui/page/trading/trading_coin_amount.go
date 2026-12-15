package trading

import (
	"errors"

	"github.com/monetarium/monetarium-node/cointype"

	"github.com/monetarium/skarb-wallet/libwallet/assets/dcr"
	walletpage "github.com/monetarium/skarb-wallet/ui/page/wallet"
)

var coinAmount = walletpage.CoinAmount

// parseCoinAmount reads a BTC or LTC amount typed as decimal text, either
// separator, into atoms: 8 decimals, as VAR's. Zero is refused, as core does.
func parseCoinAmount(s string) (uint64, error) {
	atoms, err := dcr.ParseAmountToAtomsBig(s, cointype.CoinTypeVAR)
	if err != nil {
		return 0, err
	}
	if !atoms.IsInt64() { // core's outputs are int64
		return 0, errors.New("amount too large")
	}
	if atoms.Sign() == 0 {
		return 0, errors.New("amount is zero")
	}
	return atoms.Uint64(), nil
}
