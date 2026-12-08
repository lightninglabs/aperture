package challenger

import (
	"fmt"

	"github.com/btcsuite/btcd/btcutil/v2"
)

// checkAmount refuses an amount in satoshis that no invoice or payment can be
// for: a negative one, or one above the bitcoin supply. lnd only handles
// amounts whose value in millisatoshis fits in 64 bits, and every amount up to
// the supply does.
func checkAmount(sats int64) error {
	if sats < 0 || sats > int64(btcutil.MaxSatoshi) {
		return fmt.Errorf("amount of %d sats is out of range", sats)
	}

	return nil
}
