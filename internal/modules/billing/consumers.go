package billing

import (
	"log/slog"
	"time"

	"github.com/aasumitro/stratum/internal/contracts/events"
	"github.com/aasumitro/stratum/internal/platform/messaging"
)

// Dead-letter exchange/queue for every consumer this module owns — see
// Consumers' own doc comment on the handler-owner convention.
const (
	exchangeBillingDLX = "billing.events.dlx"
	exchangeBillingDLQ = "billing.events.dlq"
)

// Consumers builds every RabbitMQ consumer whose handler this module owns —
// mirrors Register's role for HTTP routes. Ownership is handler-owner, not
// exchange-owner: HandleOrganizationCreated lives here because
// billing.Worker runs it, even though it reads from organization's exchange.
func (m *Module) Consumers(mqConn *messaging.Connection, log *slog.Logger) []*messaging.Consumer {
	return []*messaging.Consumer{
		// billing: provision subscription on new organization
		messaging.NewConsumer(mqConn, messaging.ConsumerSpec{
			Exchange: messaging.ExchangeSpec{Name: events.ExchangeOrganization},
			Queue: messaging.QueueSpec{
				Name:                 "billing.organization-created",
				BindingKeys:          []string{events.RoutingKeyOrganizationCreated},
				MaxDeliveries:        5,
				RetryMinDelay:        2 * time.Second,
				RetryMaxDelay:        60 * time.Second,
				DeadLetterExchange:   exchangeBillingDLX,
				DeadLetterRoutingKey: "billing.organization-created",
			},
			DLX:           messaging.DLXSpec{ExchangeName: exchangeBillingDLX, QueueName: exchangeBillingDLQ},
			PrefetchCount: 10,
		}, m.Worker.HandleOrganizationCreated, log),

		// billing: check subscription expiry (scheduled as an outbox row with a
		// future not_before; the relay publishes it here once it comes due)
		messaging.NewConsumer(mqConn, messaging.ConsumerSpec{
			Exchange: messaging.ExchangeSpec{Name: events.ExchangeBilling},
			Queue: messaging.QueueSpec{
				Name:                 "billing.subscription-check",
				BindingKeys:          []string{events.RoutingKeySubscriptionCheck},
				MaxDeliveries:        5,
				RetryMinDelay:        2 * time.Second,
				RetryMaxDelay:        60 * time.Second,
				DeadLetterExchange:   exchangeBillingDLX,
				DeadLetterRoutingKey: "billing.subscription-check",
			},
			DLX:           messaging.DLXSpec{ExchangeName: exchangeBillingDLX, QueueName: exchangeBillingDLQ},
			PrefetchCount: 10,
		}, m.Worker.HandleSubscriptionCheck, log),

		// billing: renewal reminder (outbox row with not_before ~7 days before
		// expiry; the relay publishes it here once it comes due)
		messaging.NewConsumer(mqConn, messaging.ConsumerSpec{
			Exchange: messaging.ExchangeSpec{Name: events.ExchangeBilling},
			Queue: messaging.QueueSpec{
				Name:                 "billing.subscription-remind",
				BindingKeys:          []string{events.RoutingKeySubscriptionRemind},
				MaxDeliveries:        5,
				RetryMinDelay:        2 * time.Second,
				RetryMaxDelay:        60 * time.Second,
				DeadLetterExchange:   exchangeBillingDLX,
				DeadLetterRoutingKey: "billing.subscription-remind",
			},
			DLX:           messaging.DLXSpec{ExchangeName: exchangeBillingDLX, QueueName: exchangeBillingDLQ},
			PrefetchCount: 10,
		}, m.Worker.HandleSubscriptionRemind, log),

		// billing: dunning day-3 check (outbox row with not_before 3 days after
		// a failed payment). Only this queue binds the scheduled key; a notice
		// that still applies is published as RoutingKeyInvoicePaymentReminder.
		messaging.NewConsumer(mqConn, messaging.ConsumerSpec{
			Exchange: messaging.ExchangeSpec{Name: events.ExchangeBilling},
			Queue: messaging.QueueSpec{
				Name:                 "billing.subscription-payment-remind",
				BindingKeys:          []string{events.RoutingKeySubscriptionPaymentRemind},
				MaxDeliveries:        5,
				RetryMinDelay:        2 * time.Second,
				RetryMaxDelay:        60 * time.Second,
				DeadLetterExchange:   exchangeBillingDLX,
				DeadLetterRoutingKey: "billing.subscription-payment-remind",
			},
			DLX:           messaging.DLXSpec{ExchangeName: exchangeBillingDLX, QueueName: exchangeBillingDLQ},
			PrefetchCount: 10,
		}, m.Worker.HandleSubscriptionPaymentRemind, log),

		// billing: dunning final check (outbox row with not_before 7 days after
		// a failed payment, or 6 days after a period ended unpaid into grace).
		// Only this queue binds the scheduled key; a notice
		// that still applies is published as RoutingKeyInvoicePaymentFinalNotice.
		messaging.NewConsumer(mqConn, messaging.ConsumerSpec{
			Exchange: messaging.ExchangeSpec{Name: events.ExchangeBilling},
			Queue: messaging.QueueSpec{
				Name:                 "billing.subscription-payment-final",
				BindingKeys:          []string{events.RoutingKeySubscriptionPaymentFinal},
				MaxDeliveries:        5,
				RetryMinDelay:        2 * time.Second,
				RetryMaxDelay:        60 * time.Second,
				DeadLetterExchange:   exchangeBillingDLX,
				DeadLetterRoutingKey: "billing.subscription-payment-final",
			},
			DLX:           messaging.DLXSpec{ExchangeName: exchangeBillingDLX, QueueName: exchangeBillingDLQ},
			PrefetchCount: 10,
		}, m.Worker.HandleSubscriptionPaymentFinal, log),

		// billing: auto-generate renewal invoice (outbox row with not_before ~3
		// days before expiry; the relay publishes it here once it comes due)
		messaging.NewConsumer(mqConn, messaging.ConsumerSpec{
			Exchange: messaging.ExchangeSpec{Name: events.ExchangeBilling},
			Queue: messaging.QueueSpec{
				Name:                 "billing.subscription-auto-invoice",
				BindingKeys:          []string{events.RoutingKeySubscriptionAutoInvoice},
				MaxDeliveries:        5,
				RetryMinDelay:        2 * time.Second,
				RetryMaxDelay:        60 * time.Second,
				DeadLetterExchange:   exchangeBillingDLX,
				DeadLetterRoutingKey: "billing.subscription-auto-invoice",
			},
			DLX:           messaging.DLXSpec{ExchangeName: exchangeBillingDLX, QueueName: exchangeBillingDLQ},
			PrefetchCount: 10,
		}, m.Worker.HandleSubscriptionAutoInvoice, log),

		// billing: close a locally expired payment link's checkout at its
		// provider (outbox row written wherever links are expired)
		messaging.NewConsumer(mqConn, messaging.ConsumerSpec{
			Exchange: messaging.ExchangeSpec{Name: events.ExchangeBilling},
			Queue: messaging.QueueSpec{
				Name:                 "billing.payment-link-expire",
				BindingKeys:          []string{events.RoutingKeyPaymentLinkExpire},
				MaxDeliveries:        5,
				RetryMinDelay:        2 * time.Second,
				RetryMaxDelay:        60 * time.Second,
				DeadLetterExchange:   exchangeBillingDLX,
				DeadLetterRoutingKey: "billing.payment-link-expire",
			},
			DLX:           messaging.DLXSpec{ExchangeName: exchangeBillingDLX, QueueName: exchangeBillingDLQ},
			PrefetchCount: 10,
		}, m.Worker.HandlePaymentLinkExpire, log),

		// billing: apply an operator's mark-paid from Studio (Studio writes
		// the outbox row directly)
		messaging.NewConsumer(mqConn, messaging.ConsumerSpec{
			Exchange: messaging.ExchangeSpec{Name: events.ExchangeBilling},
			Queue: messaging.QueueSpec{
				Name:                 "billing.invoice-mark-paid",
				BindingKeys:          []string{events.RoutingKeyInvoiceMarkPaid},
				MaxDeliveries:        5,
				RetryMinDelay:        2 * time.Second,
				RetryMaxDelay:        60 * time.Second,
				DeadLetterExchange:   exchangeBillingDLX,
				DeadLetterRoutingKey: "billing.invoice-mark-paid",
			},
			DLX:           messaging.DLXSpec{ExchangeName: exchangeBillingDLX, QueueName: exchangeBillingDLQ},
			PrefetchCount: 10,
		}, m.Worker.HandleInvoiceMarkPaid, log),

		// billing: apply a scheduled downgrade / add-on decrease at its boundary
		messaging.NewConsumer(mqConn, messaging.ConsumerSpec{
			Exchange: messaging.ExchangeSpec{Name: events.ExchangeBilling},
			Queue: messaging.QueueSpec{
				Name:                 "billing.subscription-apply-scheduled",
				BindingKeys:          []string{events.RoutingKeySubscriptionApplyScheduled},
				MaxDeliveries:        5,
				RetryMinDelay:        2 * time.Second,
				RetryMaxDelay:        60 * time.Second,
				DeadLetterExchange:   exchangeBillingDLX,
				DeadLetterRoutingKey: "billing.subscription-apply-scheduled",
			},
			DLX:           messaging.DLXSpec{ExchangeName: exchangeBillingDLX, QueueName: exchangeBillingDLQ},
			PrefetchCount: 10,
		}, m.Worker.HandleApplyScheduled, log),

		// billing: finish a Resume whose reissued invoice a coupon now covers
		messaging.NewConsumer(mqConn, messaging.ConsumerSpec{
			Exchange: messaging.ExchangeSpec{Name: events.ExchangeBilling},
			Queue: messaging.QueueSpec{
				Name:                 "billing.subscription-resume-covered",
				BindingKeys:          []string{events.RoutingKeySubscriptionResumeCovered},
				MaxDeliveries:        5,
				RetryMinDelay:        2 * time.Second,
				RetryMaxDelay:        60 * time.Second,
				DeadLetterExchange:   exchangeBillingDLX,
				DeadLetterRoutingKey: "billing.subscription-resume-covered",
			},
			DLX:           messaging.DLXSpec{ExchangeName: exchangeBillingDLX, QueueName: exchangeBillingDLQ},
			PrefetchCount: 10,
		}, m.Worker.HandleCoveredResume, log),

		// billing: a Studio operator's trial extension and plan change
		messaging.NewConsumer(mqConn, messaging.ConsumerSpec{
			Exchange: messaging.ExchangeSpec{Name: events.ExchangeBilling},
			Queue: messaging.QueueSpec{
				Name:                 "billing.operator-trial-extend",
				BindingKeys:          []string{events.RoutingKeyOperatorTrialExtend},
				MaxDeliveries:        5,
				RetryMinDelay:        2 * time.Second,
				RetryMaxDelay:        60 * time.Second,
				DeadLetterExchange:   exchangeBillingDLX,
				DeadLetterRoutingKey: "billing.operator-trial-extend",
			},
			DLX:           messaging.DLXSpec{ExchangeName: exchangeBillingDLX, QueueName: exchangeBillingDLQ},
			PrefetchCount: 10,
		}, m.Worker.HandleOperatorTrialExtend, log),
		messaging.NewConsumer(mqConn, messaging.ConsumerSpec{
			Exchange: messaging.ExchangeSpec{Name: events.ExchangeBilling},
			Queue: messaging.QueueSpec{
				Name:                 "billing.operator-plan-change",
				BindingKeys:          []string{events.RoutingKeyOperatorPlanChange},
				MaxDeliveries:        5,
				RetryMinDelay:        2 * time.Second,
				RetryMaxDelay:        60 * time.Second,
				DeadLetterExchange:   exchangeBillingDLX,
				DeadLetterRoutingKey: "billing.operator-plan-change",
			},
			DLX:           messaging.DLXSpec{ExchangeName: exchangeBillingDLX, QueueName: exchangeBillingDLQ},
			PrefetchCount: 10,
		}, m.Worker.HandleOperatorPlanChange, log),

		// billing: cancel subscription when organization is deleted
		messaging.NewConsumer(mqConn, messaging.ConsumerSpec{
			Exchange: messaging.ExchangeSpec{Name: events.ExchangeOrganization},
			Queue: messaging.QueueSpec{
				Name:                 "billing.organization-deleted",
				BindingKeys:          []string{events.RoutingKeyOrganizationDeleted},
				MaxDeliveries:        5,
				RetryMinDelay:        2 * time.Second,
				RetryMaxDelay:        60 * time.Second,
				DeadLetterExchange:   exchangeBillingDLX,
				DeadLetterRoutingKey: "billing.organization-deleted",
			},
			DLX:           messaging.DLXSpec{ExchangeName: exchangeBillingDLX, QueueName: exchangeBillingDLQ},
			PrefetchCount: 10,
		}, m.Worker.HandleOrganizationDeleted, log),
	}
}
