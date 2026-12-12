package main

import (
	"context"
	"log"
	"os"
	"os/signal"
	"time"

	"intentguard.ai/internal/config"
	"intentguard.ai/internal/db"
	"intentguard.ai/internal/effecthttp"
	"intentguard.ai/internal/provider/stripe"
	"intentguard.ai/internal/telemetry"
)

func main() {
	stopTracing, err := telemetry.Setup("payproof-worker")
	if err != nil {
		log.Fatal(err)
	}
	defer stopTracing()
	cfg, err := config.FromEnv()
	if err != nil {
		log.Fatal(err)
	}
	database, err := db.New(cfg)
	if err != nil {
		log.Fatal(err)
	}
	defer database.Close()
	if key := os.Getenv("STRIPE_TEST_SECRET_KEY"); key != "" {
		sandbox, err := stripe.NewSandboxProvider(key, os.Getenv("INTENTGUARD_STRIPE_WEBHOOK_SECRET"))
		if err != nil {
			log.Fatal(err)
		}
		if err := configureRefundSandbox(sandbox); err != nil {
			log.Fatal(err)
		}
		checkout := stripe.SandboxCheckout{SandboxProvider: sandbox}
		database.SetStripeRefundClassifier(checkout)
		database.SetStripeFailureReader(checkout)
		database.SetStripeDisputeReader(checkout)
	}
	effects, err := db.New(cfg)
	if err != nil {
		log.Fatal(err)
	}
	defer effects.Close()

	var adapter db.CompensationAdapter = db.ReferenceCompensation{Database: effects}
	if destination := os.Getenv("INTENTGUARD_REFERENCE_EFFECT_URL"); destination != "" {
		adapter, err = effecthttp.NewClient(destination, os.Getenv("INTENTGUARD_REFERENCE_EFFECT_TOKEN"))
		if err != nil {
			log.Fatal(err)
		}
	}
	var fulfillment db.FulfillmentAdapter
	if destination := os.Getenv("INTENTGUARD_REFERENCE_FULFILLMENT_URL"); destination != "" {
		client, clientErr := effecthttp.NewFulfillmentClient(destination, os.Getenv("INTENTGUARD_REFERENCE_FULFILLMENT_TOKEN"))
		if clientErr != nil {
			log.Fatal(clientErr)
		}
		fulfillment = client
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	log.Print("IntentGuard reconciliation worker started")
	for ctx.Err() == nil {
		processed, err := database.ProcessReconciliation(ctx)
		if err != nil && ctx.Err() == nil {
			log.Printf("process reconciliation job: %v", err)
		}
		inboxProcessed, inboxErr := processInbox(ctx, database)
		if inboxErr != nil && ctx.Err() == nil {
			log.Printf("process Stripe inbox: %v", inboxErr)
		}
		compensated, compensationErr := processCompensation(ctx, database, adapter)
		if compensationErr != nil && ctx.Err() == nil {
			log.Printf("process compensation: %v", compensationErr)
		}
		fulfilled := false
		if fulfillment != nil {
			var fulfillmentErr error
			fulfilled, fulfillmentErr = processExternalFulfillment(ctx, database, fulfillment)
			if fulfillmentErr != nil && ctx.Err() == nil {
				log.Printf("process external fulfillment: %v", fulfillmentErr)
			}
		}
		if processed || inboxProcessed || compensated || fulfilled {
			continue
		}
		select {
		case <-ctx.Done():
		case <-time.After(time.Second):
		}
	}
}
