package tahoma

import (
	"context"
	"errors"
)

func (s *Server) proposeWebhookRotation(ctx context.Context, run Run, name string) (string, error) {
	hook, err := scanWebhook(s.S.DB.QueryRowContext(ctx, `SELECT `+webhookCols+` FROM webhooks WHERE coworker = ? AND name = ?`, run.Coworker, name))
	if errors.Is(err, ErrNotFound) || err == nil && !hook.TrackExecutions {
		return "", forUserf("no tracked webhook named %q", name)
	}
	if err != nil {
		return "", err
	}
	digest, ok := s.S.ownSecret(hook.Coworker, webhookSecret(hook.ID))
	if !ok {
		return "", errors.New("cannot read webhook credential")
	}
	return s.sendWebhookProposal(run, webhookProposal{
		Run: run.ID, RotateID: hook.ID, KeyVersion: HashToken(digest),
		webhookIn: webhookIn{Name: hook.Name, Instruction: hook.Instruction, TrackExecutions: true},
	})
}

// Bind the approval to this hook and this key. Two pending confirmations
// cannot revoke each other's new key, even when submitted concurrently.
func (s *Store) rotateWebhookKey(coworker string, p webhookProposal, key string) (Webhook, error) {
	tx, err := s.DB.Begin()
	if err != nil {
		return Webhook{}, err
	}
	defer tx.Rollback()
	if _, err := lockCoworkersShare(tx, coworker); err != nil {
		return Webhook{}, err
	}
	hook, err := scanWebhook(tx.QueryRow(`SELECT `+webhookCols+` FROM webhooks
		WHERE id = ? AND coworker = ? AND name = ? AND track_executions = 1 FOR NO KEY UPDATE`, p.RotateID, coworker, p.Name))
	if errors.Is(err, ErrNotFound) {
		return Webhook{}, forUserf("this tracked webhook no longer exists")
	}
	if err != nil {
		return Webhook{}, err
	}
	secret := webhookSecret(hook.ID)
	if digest, ok := s.ownSecretFrom(tx, coworker, secret); !ok || HashToken(digest) != p.KeyVersion {
		return Webhook{}, forUserf("the key changed since you asked for this link. Ask again to rotate it")
	}
	if err := s.setSecret(tx, coworker, secret, HashToken(key)); err != nil {
		return Webhook{}, err
	}
	return hook, tx.Commit()
}
