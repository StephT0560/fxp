// SPDX-License-Identifier: MIT

package main

import (
	"context"
	"flag"
	"math/rand"
	"net"
	"os"
	"strings"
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

func TestCalibratedScenarioRequiresOneMaker(t *testing.T) {
	for _, roles := range []string{"market-maker,market-maker", "noise,noise"} {
		if _, _, err := scenarioConfig("realistic-day-v1", roles, 1, 2, 120, 0); err == nil {
			t.Fatalf("calibrated scenario accepted %q", roles)
		}
	}
	if _, _, err := scenarioConfig("realistic-day-v1", "market-maker,noise", 1, 2, 120, 0); err != nil {
		t.Fatal(err)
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
		if done != nil {
			<-done
		}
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
			if filled && spread == 4*profile.halfSpread && done != nil {
				cancel()
				if err := <-done; err != context.Canceled {
					t.Fatalf("scenario shutdown: %v", err)
				}
				done = nil
			}
		}
		if book := msg.GetMarketDataSnapshot(); book != nil && done == nil &&
			len(book.BidLevels) == 0 && len(book.AskLevels) == 0 {
			return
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

func TestScenarioMakerRepricesWithReplace(t *testing.T) {
	maker, exchange := net.Pipe()
	defer maker.Close()
	defer exchange.Close()
	trader := &scenarioTrader{id: "maker", conn: maker}
	book := makerBook{bid: makerQuote{id: "old", price: 100}}
	sent := make(chan error, 1)
	go func() { sent <- trader.quote("JPM", &book.bid, pb.OrderSide_BUY, 102, 10) }()
	msg, err := readFramed(exchange)
	if err != nil {
		t.Fatal(err)
	}
	if err := <-sent; err != nil {
		t.Fatal(err)
	}
	replace := msg.GetOrderCancelReplace()
	if replace == nil || replace.OrderId != "old" || replace.NewPrice != 102 || replace.NewQuantity != 0 {
		t.Fatalf("expected a price-only replace, got %v", msg)
	}
	book.report(&pb.ExecutionReport{OrderId: "old", ExecutionType: pb.ExecutionType_EXEC_FILLED,
		OrderStatus: pb.OrderStatus_ORDER_PARTIALLY_FILLED, ExecutedQuantity: 3}, time.Now())
	book.report(&pb.ExecutionReport{OrderId: "old", OrderStatus: pb.OrderStatus_ORDER_REPLACED}, time.Now())
	book.report(&pb.ExecutionReport{OrderId: replace.NewOrderId, ExecutionType: pb.ExecutionType_EXEC_FILLED,
		OrderStatus: pb.OrderStatus_ORDER_PARTIALLY_FILLED, ExecutedQuantity: 2}, time.Now())
	if book.bid.id != replace.NewOrderId || book.bid.price != 102 || book.inventory != 5 {
		t.Fatalf("quote or inventory lost across replacement: %+v", book)
	}
}

func TestScenarioInformedLimitsExcludeFreshQuotes(t *testing.T) {
	for _, tc := range []struct {
		last  int64
		side  pb.OrderSide
		limit int64
	}{{100, pb.OrderSide_BUY, 100}, {108, pb.OrderSide_SELL, 108}} {
		traderConn, exchange := net.Pipe()
		trader := scenarioTrader{id: "informed", role: informedRole, conn: traderConn}
		sent := make(chan error, 1)
		go func() {
			sent <- trader.take(&scenarioMarket{symbol: "JPM", fair: 104, last: tc.last},
				scenarioProfiles["calm-v1"], rand.New(rand.NewSource(1)))
		}()
		msg, err := readFramed(exchange)
		exchange.Close()
		traderConn.Close()
		if err != nil {
			t.Fatal(err)
		}
		if err := <-sent; err != nil {
			t.Fatal(err)
		}
		order := msg.GetNewOrder()
		if order == nil || order.Side != tc.side || order.Price != tc.limit || order.TimeInForce != pb.TimeInForce_IOC {
			t.Fatalf("incorrect favorable-side limit: %v", order)
		}
	}
}

func TestScenarioGatewayThrottleFailsReader(t *testing.T) {
	maker, exchange := net.Pipe()
	defer maker.Close()
	defer exchange.Close()
	trader := &scenarioTrader{id: "maker", conn: maker}
	failures := make(chan error, 1)
	go trader.read(context.Background(), make(chan scenarioReport), failures)
	msg := &pb.FXPMessage{Payload: &pb.FXPMessage_ErrorMessage{ErrorMessage: &pb.ErrorMessage{
		ErrorType: pb.ErrorType_RATE_LIMIT_EXCEEDED,
	}}}
	if err := sendFramed(exchange, msg); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-failures:
		if !strings.Contains(err.Error(), "RATE_LIMIT_EXCEEDED") {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("reader ignored a gateway throttle")
	}
}

func TestScenarioFlashCrashUsesShortenedDeadline(t *testing.T) {
	address := os.Getenv("FXP_TEST_SCENARIO_GATEWAY")
	if address == "" {
		t.Skip("run scripts/simday_smoke.sh to test against the live stack")
	}
	cfg, err := parseConnectionConfig(flag.NewFlagSet("test-crash", flag.ContinueOnError), []string{"-gateway", address})
	if err != nil {
		t.Fatal(err)
	}
	const symbol = "JPM"
	profile := scenarioProfiles["flash-crash-v1"]
	profile.volatility = 0
	bot, err := connectAndLogon(cfg, "test:flash-crash-observer", "test-flash-crash-observer")
	if err != nil {
		t.Fatal(err)
	}
	defer bot.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		markets := []scenarioMarket{{symbol: symbol, open: 18500, fair: 18500, last: 18500, previous: 18500}}
		done <- runScenario(ctx, cfg, markets, profile, []string{makerRole}, 7, 300*time.Second)
	}()
	deadline, _ := ctx.Deadline()
	if err := bot.SetReadDeadline(deadline); err != nil {
		t.Fatal(err)
	}
	subscribe := &pb.FXPMessage{Payload: &pb.FXPMessage_MarketDataRequest{
		MarketDataRequest: &pb.MarketDataRequest{Symbols: []string{symbol}},
	}}
	if err := sendFramed(bot, subscribe); err != nil {
		t.Fatal(err)
	}
	for baseline, crashed := false, false; ; {
		msg, err := readFramed(bot)
		if err != nil {
			t.Fatalf("expected crash and recovery within deadline (baseline=%t, crashed=%t): %v", baseline, crashed, err)
		}
		book := msg.GetMarketDataSnapshot()
		if book != nil && len(book.BidLevels) > 0 && len(book.AskLevels) > 0 {
			mid := (book.BidLevels[0].Price + book.AskLevels[0].Price) / 2
			if baseline && mid < 18300 {
				crashed = true
			}
			if mid == 18500 {
				baseline = true
				if crashed {
					if err := <-done; err != nil {
						t.Fatal(err)
					}
					return
				}
			}
		}
		if book != nil || msg.GetErrorMessage() != nil {
			time.Sleep(75 * time.Millisecond)
			if err := sendFramed(bot, subscribe); err != nil {
				t.Fatal(err)
			}
		}
	}
}
