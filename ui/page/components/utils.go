package components

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"image"
	"image/color"
	"strings"
	"time"

	"gioui.org/layout"
	"gioui.org/unit"
	"github.com/monetarium/monetarium-wallet/pgpwordlist"

	"github.com/monetarium/monetarium-node/dcrutil"
	sharedW "github.com/monetarium/skarb-wallet/libwallet/assets/wallet"
	libutils "github.com/monetarium/skarb-wallet/libwallet/utils"
	"github.com/monetarium/skarb-wallet/ui/cryptomaterial"
	"github.com/monetarium/skarb-wallet/ui/load"
	"github.com/monetarium/skarb-wallet/ui/values"
	"github.com/tyler-smith/go-bip39"
	qrcode "github.com/yeqown/go-qrcode"
)

const (
	// MinSeedBytes is the minimum number of bytes allowed for a seed.
	MinSeedBytes = 16

	// MaxSeedBytes is the maximum number of bytes allowed for a seed.
	MaxSeedBytes = 64
)

// done returns whether the context's Done channel was closed due to
// cancellation or exceeded deadline.
func ContextDone(ctx context.Context) bool {
	select {
	case <-ctx.Done():
		return true
	default:
		return false
	}
}

// RetryFunc implements retry policy for processes that needs to be executed
// after initial failure.
func RetryFunc(retryAttempts int, sleepDur time.Duration, funcDesc string, errFunc func() error) (int, error) {
	var err error
	for i := 0; i < retryAttempts; i++ {
		if i > 0 {
			if i > 1 {
				sleepDur *= 2
			}
			log.Errorf("waiting %s to retry function %s after error: %v\n", sleepDur, funcDesc, err)
			time.Sleep(sleepDur)
		}
		err = errFunc()
		if err == nil {
			return i, nil
		}
	}

	return retryAttempts, fmt.Errorf("last error: %s", err)
}

// SeedWordsToHex will convert seedWords from list of words to hex string
func SeedWordsToHex(seedWords string, wordSeedType sharedW.WordSeedType) (string, error) {
	var seedHex string
	var entropy []byte
	var err error
	if wordSeedType == sharedW.WordSeed33 {
		words := strings.Split(strings.TrimSpace(seedWords), " ")
		entropy, err = pgpwordlist.DecodeMnemonics(words)
		if checksumByte(entropy[:len(entropy)-1]) != entropy[len(entropy)-1] {
			return seedHex, fmt.Errorf("seed checksum mismatch")
		}
		entropy = entropy[:len(entropy)-1]

		if len(entropy) < MinSeedBytes || len(entropy) > MaxSeedBytes {
			return seedHex, fmt.Errorf("invalid seed bytes length")
		}
	} else {
		entropy, err = bip39.EntropyFromMnemonic(seedWords)
	}

	if err != nil {
		return "", err
	}

	seedHex = hex.EncodeToString(entropy)
	return seedHex, nil
}

// checksumByte returns the checksum byte used at the end of the seed mnemonic
// encoding. The "checksum" is the first byte of the double SHA256.
func checksumByte(data []byte) byte {
	intermediateHash := sha256.Sum256(data)
	return sha256.Sum256(intermediateHash[:])[0]
}

func LayoutIconAndTextWithSize(l *load.Load, gtx C, text string, col color.NRGBA, size unit.Sp, iconSize unit.Dp) D {
	return layout.Inset{Right: values.MarginPadding12}.Layout(gtx, func(gtx C) D {
		return layout.Flex{Alignment: layout.Middle}.Layout(gtx,
			layout.Rigid(func(gtx C) D {
				return layout.Inset{
					Right: values.MarginPadding5,
				}.Layout(gtx, func(gtx C) D {
					ic := cryptomaterial.NewIcon(l.Theme.Icons.DotIcon)
					ic.Color = col
					return ic.Layout(gtx, iconSize)
				})
			}),
			layout.Rigid(func(gtx C) D {
				txt := l.Theme.Label(size, text)
				txt.Color = l.Theme.Color.GrayText2
				return txt.Layout(gtx)
			}),
		)
	})
}

func SetWalletLogo(l *load.Load, gtx C, assetType libutils.AssetType, size unit.Dp) D {
	image := CoinImageBySymbol(l, assetType, false)
	if image != nil {
		return image.LayoutSize(gtx, size)
	}
	return D{}
}

// LayoutOrderAmount is currently dead (no call sites), kept for the legacy
// order-rendering surface. The float64 input channel makes this unusable
// for SKA: dcrutil.NewAmount multiplies by 1e8 (VAR atoms/coin), and
// float64's 53-bit mantissa drops the last ~3 decimal digits of a
// 18-decimal SKA value before this function ever sees it. If a caller
// needs to render a SKA order amount, switch to FormatTxAmountBig with a
// string-atoms channel, don't extend this signature. The explicit SKA
// rejection below is a sentinel — better an obviously-broken label than
// a quietly-truncated number routed through dcrutil.Amount.
func LayoutOrderAmount(l *load.Load, gtx C, assetType string, amount float64) D {
	var convertedAmountStr string

	if strings.ToLower(assetType) == libutils.DCRWalletAsset.ToStringLower() {
		convertedAmount, _ := dcrutil.NewAmount(amount)
		convertedAmountStr = convertedAmount.String()
	} else {
		convertedAmountStr = "Unsupported asset type"
	}

	return l.Theme.Label(l.ConvertTextSize(values.TextSize16), convertedAmountStr).Layout(gtx)
}

func GetWordSeedTypeDropdownItems() []cryptomaterial.DropDownItem {
	return []cryptomaterial.DropDownItem{
		{Text: values.String(values.Str12WordSeed)},
		{Text: values.String(values.Str24WordSeed)},
		{Text: values.String(values.Str33WordSeed)},
	}
}

func GetWordSeedType(val string) sharedW.WordSeedType {
	switch val {
	case values.String(values.Str12WordSeed):
		return sharedW.WordSeed12
	case values.String(values.Str24WordSeed):
		return sharedW.WordSeed24
	case values.String(values.Str33WordSeed):
		return sharedW.WordSeed33
	default:
		return 0
	}
}

// AddressQR is addr's QR code, with logo in its middle when not nil.
func AddressQR(addr string, logo *cryptomaterial.Image) (image.Image, error) {
	var opts []qrcode.ImageOption
	if logo != nil {
		opts = append(opts, qrcode.WithLogoImage(logo))
	}
	q, err := qrcode.New(addr, opts...)
	if err != nil {
		return nil, err
	}
	var b bytes.Buffer
	if err := q.SaveTo(&b); err != nil {
		return nil, err
	}
	img, _, err := image.Decode(&b)
	return img, err
}
