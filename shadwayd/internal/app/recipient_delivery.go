package app

import (
	"context"
	"encoding/base64"
	"errors"
	"net/url"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/config"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/recipients"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

type recipientDelivery struct {
	graph           *providerGraph
	verificationURL string
	smsFrom         string
}

var _ recipients.Sender = (*recipientDelivery)(nil)

func (d *recipientDelivery) Ready(kind string) bool {
	switch kind {
	case "email":
		return d.graph.email != nil && d.verificationURL != ""
	case "phone":
		return d.graph.sms != nil && d.smsFrom != ""
	default:
		return false
	}
}

func (d *recipientDelivery) SendVerification(ctx context.Context, delivery recipients.Delivery) error {
	if !d.Ready(delivery.Kind) {
		return recipients.ErrDeliveryUnavailable
	}
	if delivery.Kind == "phone" {
		return d.graph.sms.SendOwnershipOTP(ctx, d.smsFrom, delivery.Destination, delivery.Secret, delivery.ChallengeID)
	}
	link, err := url.Parse(d.verificationURL)
	if err != nil {
		return err
	}
	query := link.Query()
	query.Set("challenge_id", delivery.ChallengeID)
	link.RawQuery = query.Encode()
	// The proof stays in the URL fragment so it is not sent in HTTP requests or
	// access logs. The dashboard submits it explicitly through authenticated POST.
	link.Fragment = "code=" + url.QueryEscape(delivery.Secret)
	return d.graph.email.SendOwnershipLink(ctx, delivery.Destination, link.String(), delivery.ChallengeID)
}

func newRecipientService(cfg config.Config, store *storage.Store, graph *providerGraph) (*recipients.Service, error) {
	if cfg.RecipientVerificationURL != "" {
		link, err := url.Parse(cfg.RecipientVerificationURL)
		if err != nil || link.Scheme != "https" || link.Host == "" || link.User != nil || link.Fragment != "" {
			return nil, errors.New("app: recipient verification URL must use HTTPS without credentials or fragment")
		}
	}
	from := cfg.VerificationSMSFrom
	if from != "" {
		canonical, err := recipients.CanonicalDestination("phone", from)
		if err != nil {
			return nil, err
		}
		from = canonical
	}
	key, err := base64.StdEncoding.DecodeString(cfg.WebhookMasterKey)
	if err != nil {
		return nil, err
	}
	return recipients.New(store, &recipientDelivery{graph: graph, verificationURL: cfg.RecipientVerificationURL, smsFrom: from}, key)
}
