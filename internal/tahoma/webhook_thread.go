package tahoma

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"regexp"
	"unicode/utf8"
)

var (
	webhookFieldRe  = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,63}$`)
	webhookStringRe = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.:/-]{0,127}$`)
	webhookNumberRe = regexp.MustCompile(`^[0-9]{1,20}$`)
)

// webhookGroup reads only the authenticated body. A field must occur exactly once,
// including escaped spellings of its name. Preserve integer digits (no float64
// rounding) and keep a JSON number distinct from a string with the same digits.
func webhookGroup(hook Webhook, body []byte) []byte {
	if !utf8.Valid(body) || !json.Valid(body) {
		return nil
	}
	d := json.NewDecoder(bytes.NewReader(body))
	if first, err := d.Token(); err != nil || first != json.Delim('{') {
		return nil
	}
	var id string
	for d.More() {
		key, err := d.Token()
		var raw json.RawMessage
		if err != nil || d.Decode(&raw) != nil {
			return nil
		}
		if key != hook.GroupBy {
			continue
		}
		if id != "" {
			return nil
		}
		if webhookNumberRe.Match(raw) {
			id = "n:" + string(raw)
		} else {
			var s string
			if json.Unmarshal(raw, &s) != nil || !webhookStringRe.MatchString(s) {
				return nil
			}
			id = "s:" + s
		}
	}
	if id == "" {
		return nil
	}
	sum := sha256.Sum256([]byte(hook.ID + "\x00" + hook.GroupBy + "\x00" + id))
	return sum[:]
}

// webhookConversation runs under acceptWebhook's lock on the webhook. A group
// can only find a conversation made here. In particular a sender's ID is never
// used as a conversation number, a channel, or a Slack thread timestamp.
func webhookConversation(tx Tx, hook Webhook, group []byte, at int64) (int64, error) {
	var conv int64
	if group != nil {
		err := tx.QueryRow(`SELECT c.id FROM webhook_threads t JOIN conversations c ON c.id = t.conversation
			WHERE t.webhook = ? AND t.group_hash = ? AND c.coworker = ? AND c.channel = ?
			AND (c.kind = ? OR (c.kind = ? AND c.channel <> '')) FOR UPDATE OF c`,
			hook.ID, group, hook.Coworker, hook.Channel, ConvScheduled, ConvSlack).Scan(&conv)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return 0, err
		}
		if err == nil {
			// The conversation lock conflicts with the foreign key check on a new
			// run. Check history in a fresh snapshot after taking that lock. If
			// a person or another trigger joined, leave their conversation alone.
			var exclusive bool
			if err := tx.QueryRow(`SELECT coalesce(bool_and(trigger_kind = 'webhook' AND trigger_user = ? AND coworker = ?), false)
				FROM runs WHERE conversation = ?`, hook.ID, hook.Coworker, conv).Scan(&exclusive); err != nil {
				return 0, err
			}
			if exclusive {
				_, err := tx.Exec(`UPDATE conversations SET updated_at = ? WHERE id = ?`, at, conv)
				return conv, err
			}
		}
	}
	// A fresh placeholder must never adopt a pre-existing conversation, even
	// on a collision. The first Slack post can adopt its actual thread as usual.
	if err := tx.QueryRow(`INSERT INTO conversations (coworker, channel, thread_ts, title, kind, created_at, updated_at)
		VALUES (?,?,?,?,?,?,?) RETURNING id`, hook.Coworker, hook.Channel, "local-"+rand.Text(), "🪝 "+hook.Name,
		ConvScheduled, at, at).Scan(&conv); err != nil {
		return 0, err
	}
	if group != nil {
		if _, err := tx.Exec(`INSERT INTO webhook_threads (webhook, group_hash, conversation) VALUES (?,?,?)
			ON CONFLICT (webhook, group_hash) DO UPDATE SET conversation = excluded.conversation`, hook.ID, group, conv); err != nil {
			return 0, err
		}
	}
	return conv, nil
}
