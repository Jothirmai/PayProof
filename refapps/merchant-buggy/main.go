// Reference merchant — shop-buggy (vulnerable implementation)
// Has a non-atomic check-then-insert dedupe: passes sequential delivery but
// double-fulfills under concurrent delivery (LCY-03, LCY-18 violation).
package main

import (
	"fmt"
	"log"
	"net/http"
	"sync"
)

var (
	mu           sync.Mutex // NOT used around the critical section — the bug
	fulfilled    = make(map[string]bool)
	orderStates  = make(map[string]string)
	eventDedupe  = make(map[string]bool)
	fulfillCount = make(map[string]int) // track fulfillment count for detection
)

func webhookHandler(w http.ResponseWriter, r *http.Request) {
	eventID := r.Header.Get("Idempotency-Key")
	paymentID := r.URL.Query().Get("payment_intent")

	// BUG: non-atomic check-then-insert. Two concurrent requests both see
	// eventDedupe[eventID] == false, both proceed to fulfill.
	if eventDedupe[eventID] {
		w.WriteHeader(200)
		fmt.Fprintf(w, "duplicate event %s ignored", eventID)
		return
	}

	// Simulate a yield point between check and insert (race window)
	// In production this would be a DB call; here we just proceed.
	eventDedupe[eventID] = true

	if orderStates[paymentID] != "succeeded" {
		w.WriteHeader(200)
		fmt.Fprintf(w, "payment %s not yet succeeded", paymentID)
		return
	}

	// BUG: no check on fulfilled[paymentID] before fulfilling
	fulfilled[paymentID] = true
	fulfillCount[paymentID]++
	w.WriteHeader(200)
	fmt.Fprintf(w, "payment %s fulfilled (count=%d)", paymentID, fulfillCount[paymentID])
}

func paymentSucceededHandler(w http.ResponseWriter, r *http.Request) {
	paymentID := r.URL.Query().Get("payment_intent")
	mu.Lock()
	orderStates[paymentID] = "succeeded"
	mu.Unlock()
	w.WriteHeader(200)
	fmt.Fprintf(w, "payment %s marked succeeded", paymentID)
}

func fulfillmentCountHandler(w http.ResponseWriter, r *http.Request) {
	paymentID := r.URL.Query().Get("payment_intent")
	mu.Lock()
	count := fulfillCount[paymentID]
	mu.Unlock()
	w.WriteHeader(200)
	fmt.Fprintf(w, "payment %s fulfillment count: %d", paymentID, count)
}

func main() {
	http.HandleFunc("/v1/webhooks/stripe", webhookHandler)
	http.HandleFunc("/payment/succeeded", paymentSucceededHandler)
	http.HandleFunc("/fulfillment/count", fulfillmentCountHandler)
	log.Println("shop-buggy listening on :8091")
	log.Fatal(http.ListenAndServe(":8091", nil))
}
