// SPDX-License-Identifier: MIT

package main

import (
	"context"
	"flag"
	"os"
	"testing"
	"time"

	pb "go_gateway/protobuf"
)

func TestScenarioConfiguration(t *testing.T) {
	if _, _, err := scenarioConfig("calm-v1", "market-maker,momentum,mean-reversion,informed,noise", 2, 5, 300, 0); err != nil {
		t.Fatal(err)
	}
	for _, args := range []struct {
		id, roles                         string
		symbols, count, duration, opening int
	}{
		{"calm-v2", makerRole, 2, 1, 300, 0},
		{"calm-v1", "unknown", 2, 1, 300, 0},
		{"calm-v1", makerRole, 2, 2, 300, 0},
		{"calm-v1", makerRole, 9, 1, 300, 0},
		{"calm-v1", makerRole, 2, 1, 901, 0},
		{"calm-v1", makerRole, 2, 1, 300, 10},
	} {
		if _, _, err := scenarioConfig(args.id, args.roles, args.symbols, args.count, args.duration, args.opening); err == nil {
			t.Fatalf("accepted invalid scenario %+v", args)
		}
	}
}

// The smoke stack runs this with one maker and a separate authenticated bot.
// With no other traders, only the bot's fill can trigger the widened quote.
func TestScenarioMakerRequotesAfterBotFill(t *testing.T) {
	address := os.Getenv("FXP_TEST_SCENARIO_GATEWAY")
	if address == "" {
		t.Skip("run scripts/simday_smoke.sh to test against the live stack")
	}
	cfg, err := parseConnectionConfig(flag.NewFlagSet("test-bot", flag.ContinueOnError), []string{"-gateway", address})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	const symbol = "JPM"
	profile := scenarioProfiles["calm-v1"]
	profile.volatility = 0 // Keep the baseline quote fixed until the bot trades.
	done := make(chan error, 1)
	go func() {
		markets := []scenarioMarket{{symbol: symbol, open: 18500, fair: 18500, last: 18500, previous: 18500}}
		done <- runScenario(ctx, cfg, markets, profile, []string{makerRole}, 7, 8*time.Second)
	}()
	defer func() {
		cancel()
		<-done
	}()

	bot, err := connectAndLogon(cfg, "test:reactive-maker-bot", "test-reactive-maker-bot")
	if err != nil {
		t.Fatal(err)
	}
	defer bot.Close()
	if err := bot.SetReadDeadline(time.Now().Add(6 * time.Second)); err != nil {
		t.Fatal(err)
	}
	subscribe := &pb.FXPMessage{Payload: &pb.FXPMessage_MarketDataRequest{
		MarketDataRequest: &pb.MarketDataRequest{Symbols: []string{symbol}},
	}}
	if err := sendFramed(bot, subscribe); err != nil {
		t.Fatal(err)
	}
	trader := &scenarioTrader{id: "test:reactive-maker-bot", conn: bot}
	var orderID string
	filled := false
	for {
		msg, err := readFramed(bot)
		if err != nil {
			t.Fatalf("maker quote or fill missing (order=%q, filled=%t): %v", orderID, filled, err)
		}
		if report := msg.GetExecutionReport(); report != nil && report.OrderId == orderID &&
			report.ExecutionType == pb.ExecutionType_EXEC_FILLED && report.ExecutedQuantity == 1 {
			filled = true
		}
		if book := msg.GetMarketDataSnapshot(); book != nil && len(book.BidLevels) > 0 && len(book.AskLevels) > 0 {
			spread := book.AskLevels[0].Price - book.BidLevels[0].Price
			if orderID == "" && spread == 2*profile.halfSpread {
				orderID, err = trader.order(symbol, pb.OrderSide_BUY, book.AskLevels[0].Price, 1, pb.TimeInForce_IOC)
				if err != nil {
					t.Fatal(err)
				}
			}
			if filled && spread == 4*profile.halfSpread {
				return
			}
		}
		// New snapshots are requested after book changes. Retry subscription if
		// the gateway had yet to see the first quote when the bot connected.
		if msg.GetMarketDataIncremental() != nil || msg.GetErrorMessage() != nil || msg.GetMarketDataSnapshot() != nil {
			time.Sleep(30 * time.Millisecond)
			if err := sendFramed(bot, subscribe); err != nil {
				t.Fatal(err)
			}
		}
	}
}
