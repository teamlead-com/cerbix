package store

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"

	"github.com/jackc/pgx/v5"

	"github.com/teamlead-com/cerbix/internal/domain"
)

// The ACK code of a phone delivery (FR-041b §5.2): six digits issued by the reservation (D33) to a
// user-bound SMS of an actionable kind while inbound is active (R5), unique among the codes open for
// the number under every configured key (R6), kept by the row across a re-arm unless it collides (R7).
// A call never carries one. The code leaves the store only in the reservation, for the SMS text.

// phoneAckCodeDraws bounds the draws of one mint (R6): with at most a few open codes per number among
// 10^6, 32 colliding draws in a row means something is wrong, and the event is retried instead.
const phoneAckCodeDraws = 32

// drawPhoneAckCode draws a six-digit ACK code from crypto/rand, uniformly over 000000..999999 (R6).
func drawPhoneAckCode() (string, error) {
	n, err := rand.Int(rand.Reader, big.NewInt(1_000_000))
	if err != nil {
		return "", fmt.Errorf("store: draw ACK code: %w", err)
	}
	return fmt.Sprintf("%06d", n.Int64()), nil
}

// newPhoneAckCode is the draw a reservation uses: a variable so the package's tests can script codes.
var newPhoneAckCode = drawPhoneAckCode

// errPhoneAckCodeExhausted: every draw of one mint collided with an open code of the number (R6).
var errPhoneAckCodeExhausted = errors.New("store: no free ACK code for the number after the bounded draws")

// phoneAckWanted reports whether a delivery's row carries an ACK code (§5.2, R5): the caller says it
// may (AckEligible), and the store holds it to the rule itself — an SMS, not a call (§5.2 rev 11);
// user-bound (a `number` channel's row has no person whose verified number could answer); of a kind a
// person can act on; and inbound active as this transaction reads it, so that a code nobody can use is
// never issued (P9).
func phoneAckWanted(in domain.PhoneReserveInput, route domain.PhoneInboundRoute) bool {
	return in.AckEligible && in.Kind == domain.ChannelSMS && in.UserID != "" &&
		domain.PhoneAckKind(in.AlertKind) && route.Active
}

// mintPhoneAckCodeTx returns a code no open delivery of the number holds under any of hashes (every
// configured key, R6) other than the row selfID (the re-armed row itself; "" for a new row): keep when
// it is a code and free (R7, a re-armed row keeps its code), else a
// fresh draw, up to phoneAckCodeDraws. The caller holds the number's lock (lockPhoneNumberTx), which
// every writer of an open code takes, so the code is still free when the caller writes it; the unique
// partial index (number_hash, ack_code) WHERE ack_open is the backstop.
func mintPhoneAckCodeTx(ctx context.Context, tx pgx.Tx, hashes []string, keep, selfID string) (string, error) {
	if len(hashes) == 0 {
		return "", errors.New("store: mint ACK code: the delivery has no number")
	}
	if domain.ValidPhoneAckCode(keep) {
		taken, err := phoneAckCodeTakenTx(ctx, tx, hashes, keep, selfID)
		if err != nil {
			return "", err
		}
		if !taken {
			return keep, nil
		}
	}
	for i := 0; i < phoneAckCodeDraws; i++ {
		code, err := newPhoneAckCode()
		if err != nil {
			return "", err
		}
		if !domain.ValidPhoneAckCode(code) {
			return "", errors.New("store: mint ACK code: the draw is not six digits")
		}
		taken, err := phoneAckCodeTakenTx(ctx, tx, hashes, code, selfID)
		if err != nil {
			return "", err
		}
		if !taken {
			return code, nil
		}
	}
	return "", errPhoneAckCodeExhausted
}

// phoneAckCodeTakenTx reports whether code is open on any delivery of the number under hashes other
// than selfID ("" excludes nothing): a re-armed row's own code never blocks itself. The
// column, not the 24 h age, is what the unique index holds to, so the column is what is checked: a
// code past 24 h that the leader's pass has not closed yet still blocks its digits.
func phoneAckCodeTakenTx(ctx context.Context, tx pgx.Tx, hashes []string, code, selfID string) (bool, error) {
	var taken bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM phone_deliveries
		 WHERE number_hash = ANY($1) AND ack_code = $2 AND ack_open
		   AND id <> COALESCE(NULLIF($3, '')::uuid, '00000000-0000-0000-0000-000000000000'))`,
		hashes, code, selfID).Scan(&taken); err != nil {
		return false, fmt.Errorf("store: check ACK code: %w", err)
	}
	return taken, nil
}

// phoneInboundRouteTx is the inbound path in force, as tx reads the database (R4): the stored
// telephony group's inbound state (§5.1) and the instance's route key (R2, R3). Active only when the
// state is active AND a key exists. The zero route when not active: its URLs are "" and nothing of the
// key travels further than it must. The stored document is read as stored — no secret is opened.
func phoneInboundRouteTx(ctx context.Context, tx pgx.Tx) (domain.PhoneInboundRoute, error) {
	var raw []byte
	err := tx.QueryRow(ctx, `SELECT telephony FROM instance_settings WHERE id = true`).Scan(&raw)
	if noRows(err) {
		return domain.PhoneInboundRoute{}, nil
	}
	if err != nil {
		return domain.PhoneInboundRoute{}, fmt.Errorf("store: read telephony for the inbound route: %w", err)
	}
	ts := domain.DefaultTelephonySettings()
	if len(raw) > 0 {
		var stored domain.TelephonySettings
		if err := json.Unmarshal(raw, &stored); err != nil {
			return domain.PhoneInboundRoute{}, fmt.Errorf("store: decode telephony for the inbound route: %w", err)
		}
		if stored.Configured {
			ts = stored
		}
	}
	if domain.TelephonyInboundState(ts) != domain.TelephonyInboundActive {
		return domain.PhoneInboundRoute{}, nil
	}
	key, err := instanceRouteKeyTx(ctx, tx)
	if err != nil {
		return domain.PhoneInboundRoute{}, err
	}
	if key == "" {
		return domain.PhoneInboundRoute{}, nil
	}
	return domain.PhoneInboundRoute{Active: true, BaseURL: ts.PublicBaseURL, RouteKey: key}, nil
}
