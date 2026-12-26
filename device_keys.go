package main

import (
	"context"
	"errors"
	"fmt"
	"github.com/rs/zerolog"
	"go.mau.fi/util/dbutil"
	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/crypto"
	"maunium.net/go/mautrix/id"
)

func newCryptoStore(ctx context.Context, db *dbutil.Database, device id.DeviceID, pickleKey string) (*crypto.SQLCryptoStore, error) {
	cs := crypto.NewSQLCryptoStore(db, dbutil.NoopLogger, "", device, []byte(pickleKey))
	return cs, cs.DB.Upgrade(ctx)
}

// reconcileDeviceKeys makes the crypto store agree with the homeserver about
// whether this device's keys are published. The homeserver drops them when it
// removes the device, and an interrupted first upload leaves them published but
// not marked as such. The crypto helper refuses to start in both cases.
func reconcileDeviceKeys(ctx context.Context, cli *mautrix.Client, store *Store, pickleKey string, log zerolog.Logger) error {
	cs, err := newCryptoStore(ctx, store.db, cli.DeviceID, pickleKey)
	if err != nil {
		return fmt.Errorf("open crypto store: %w", err)
	}
	stored, err := cs.FindDeviceID(ctx)
	if err != nil {
		return fmt.Errorf("find existing device: %w", err)
	}
	if stored != cli.DeviceID {
		return nil // new store, or a mismatch the crypto helper reports
	}
	account, err := cs.GetAccount(ctx)
	if err != nil {
		return fmt.Errorf("load device keys: %w", err)
	}
	if account == nil {
		return nil
	}
	resp, err := cli.QueryKeys(ctx, &mautrix.ReqQueryKeys{
		DeviceKeys: map[id.UserID]mautrix.DeviceIDList{cli.UserID: {cli.DeviceID}},
	})
	if err != nil {
		return fmt.Errorf("query own device keys: %w", err)
	}
	if resp == nil || len(resp.Failures) != 0 {
		return errors.New("homeserver could not report device keys")
	}
	published := resp.DeviceKeys[cli.UserID][cli.DeviceID].Keys
	switch {
	case account.Shared && len(published) == 0:
		// Publishing the same keys again keeps the device identity and every
		// stored session. Only the cross-signature has to be made again.
		log.Warn().Stringer("device_id", cli.DeviceID).Msg("device keys are missing on the homeserver, publishing them again")
		if err = store.SetKV(ctx, "verified_device", ""); err != nil {
			return err
		}
		account.Shared = false
	case !account.Shared && len(published) > 0 && published.GetEd25519(cli.DeviceID) == account.SigningKey():
		account.Shared = true
	default:
		return nil
	}
	return cs.PutAccount(ctx, account)
}
