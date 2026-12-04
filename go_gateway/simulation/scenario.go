// SPDX-License-Identifier: MIT

package main

import (
	"context"
	cryptorand "crypto/rand"
	"flag"
	"fmt"
	"math/rand"
	"net"
	"strings"
	"time"

	pb "go_gateway/protobuf"

	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	makerRole     = "market-maker"
	momentumRole  = "momentum"
	reversionRole = "mean-reversion"
	informedRole  = "informed"
	noiseRole     = "noise"
)

var (
	scenarioDeadline = flag.Int64("scenario-deadline-ns", 0, "Optional Unix deadline in nanoseconds for a built-in scenario")
	scenarioID       = flag.String("scenario", "", "Built-in scenario and version (for example calm-v1)")
	archetypes       = flag.String("archetypes", "", "Comma-separated participant archetypes for a built-in scenario")
)

type scenarioProfile struct {
	volatility int64
	halfSpread int64
	depth      int32
	shock      int64
	recover    bool
}

var scenarioProfiles = map[string]scenarioProfile{
	"calm-v1":           {volatility: 2, halfSpread: 4, depth: 100},
	"volatile-v1":       {volatility: 18, halfSpread: 12, depth: 75},
	"thin-liquidity-v1": {volatility: 5, halfSpread: 22, depth: 15},
	"news-shock-v1":     {volatility: 4, halfSpread: 6, depth: 90, shock: 180},
	"flash-crash-v1":    {volatility: 4, halfSpread: 8, depth: 50, shock: -350, recover: true},
}

func scenarioConfig(id, roles string, symbols, participants, duration, opening int) (scenarioProfile, []string, error) {
	profile, ok := scenarioProfiles[id]
	if !ok {
		return profile, nil, fmt.Errorf("unknown scenario %q", id)
	}
	list := strings.Split(roles, ",")
	if symbols < 1 || symbols > 8 || participants < 1 || participants > 12 ||
		len(list) != participants || duration < 1 || duration > 900 || opening != 0 {
		return profile, nil, fmt.Errorf("invalid scenario limits")
	}
	for _, role := range list {
		switch role {
		case makerRole, momentumRole, reversionRole, informedRole, noiseRole:
		default:
			return profile, nil, fmt.Errorf("unknown archetype %q", role)
		}
	}
	return profile, list, nil
}

type scenarioMarket struct {
	symbol                     string
	open, fair, last, previous int64
}

func (s *scenarioMarket) observe(price int64) {
	// Multiple participants can receive a fill at the same trade price.
	if s.last != price {
		s.previous, s.last = s.last, price
	}
}

func (p scenarioProfile) offset(progress float64) int64 {
	if progress < 0.4 {
		return 0
	}
	if p.recover {
		return int64(float64(p.shock) * max(0, (0.7-progress)/0.3))
	}
	return p.shock
}

type makerQuote struct {
	id               string
	price            int64
	replacementID    string
	replacementPrice int64
}

type makerBook struct {
	bid, ask  makerQuote
	inventory int64
	lastFill  time.Time
}

func (b *makerBook) prices(fair, halfSpread int64, depth int32, now time.Time) (int64, int64) {
	// Recent fills widen the spread. Long inventory lowers both quotes;
	// short inventory raises them. Bound the skew even during one-sided flow.
	skew := b.inventory * halfSpread / int64(depth)
	if skew > 2*halfSpread {
		skew = 2 * halfSpread
	}
	skew = max(skew, -2*halfSpread)
	if now.Sub(b.lastFill) < 3*time.Second {
		halfSpread *= 2
	}
	bid := max(int64(1), fair-skew-halfSpread)
	return bid, max(bid+1, fair-skew+halfSpread)
}

func (b *makerBook) report(rep *pb.ExecutionReport, now time.Time) {
	quote, sign := &b.bid, int64(1)
	if rep.OrderId != quote.id {
		quote, sign = &b.ask, -1
	}
	if quote.id == "" || rep.OrderId != quote.id {
		return
	}
	if rep.ExecutionType == pb.ExecutionType_EXEC_FILLED && rep.ExecutedQuantity > 0 {
		b.inventory += sign * int64(rep.ExecutedQuantity)
		b.lastFill = now
	}
	// The original stays live until the engine acknowledges the replacement.
	if rep.OrderStatus == pb.OrderStatus_ORDER_REPLACED && quote.replacementID != "" {
		*quote = makerQuote{id: quote.replacementID, price: quote.replacementPrice}
		return
	}
	if rep.OrderStatus == pb.OrderStatus_ORDER_REJECTED && rep.OrigOrderId != "" {
		quote.replacementID = ""
		return
	}
	switch rep.OrderStatus {
	case pb.OrderStatus_ORDER_FILLED, pb.OrderStatus_ORDER_CANCELED,
		pb.OrderStatus_ORDER_REJECTED, pb.OrderStatus_ORDER_EXPIRED:
		*quote = makerQuote{}
	}
}

type scenarioTrader struct {
	id, role string
	conn     net.Conn
	seq      uint64
	books    []makerBook
}

func (t *scenarioTrader) send(msg *pb.FXPMessage) error {
	if err := t.conn.SetWriteDeadline(time.Now().Add(time.Second)); err != nil {
		return err
	}
	return sendFramed(t.conn, msg)
}

func (t *scenarioTrader) order(symbol string, side pb.OrderSide, price int64, size int32, tif pb.TimeInForce) (string, error) {
	t.seq++
	id := fmt.Sprintf("%s-%d", t.id, t.seq)
	return id, t.send(&pb.FXPMessage{Payload: &pb.FXPMessage_NewOrder{NewOrder: &pb.NewOrderSingle{
		Header:  &pb.FXPHeader{ProtocolVersion: "1.1", SequenceNumber: t.seq},
		OrderId: id, Sender: t.id, Receiver: "FXPExchange", Symbol: symbol,
		Price: price, Side: side, Quantity: size, OrderType: pb.OrderType_LIMIT,
		TimeInForce: tif, Timestamp: timestamppb.Now(),
	}}})
}

func (t *scenarioTrader) quote(symbol string, q *makerQuote, side pb.OrderSide, price int64, size int32) error {
	if q.id == "" {
		id, err := t.order(symbol, side, price, size, pb.TimeInForce_DAY)
		*q = makerQuote{id: id, price: price}
		return err
	}
	if q.replacementID != "" || q.price == price {
		return nil
	}
	t.seq++
	q.replacementID = fmt.Sprintf("%s-%d", t.id, t.seq)
	q.replacementPrice = price
	return t.send(&pb.FXPMessage{Payload: &pb.FXPMessage_OrderCancelReplace{OrderCancelReplace: &pb.OrderCancelReplaceRequest{
		Header:  &pb.FXPHeader{ProtocolVersion: "1.1", SequenceNumber: t.seq},
		OrderId: q.id, NewOrderId: q.replacementID, ClientReplaceId: q.replacementID,
		Symbol: symbol, Sender: t.id, Receiver: "FXPExchange", NewPrice: price, Timestamp: timestamppb.Now(),
	}}})
}

func (t *scenarioTrader) take(s *scenarioMarket, p scenarioProfile, rng *rand.Rand) error {
	var signal int64
	switch t.role {
	case momentumRole:
		signal = s.last - s.previous
	case reversionRole:
		signal = s.fair - s.last
	case informedRole:
		signal = s.fair - s.last
		if signal > -p.halfSpread && signal < p.halfSpread {
			return nil
		}
	case noiseRole:
		signal = int64(2*rng.Intn(2) - 1)
	}
	if signal == 0 {
		return nil
	}
	// An informed trader crosses stale quotes using its private fair value.
	// Other takers use a collar around the last observed execution.
	side, price := pb.OrderSide_BUY, s.last+4*p.halfSpread
	if signal < 0 {
		side, price = pb.OrderSide_SELL, max(int64(1), s.last-4*p.halfSpread)
	}
	if t.role == informedRole {
		price = s.fair - p.halfSpread
		if side == pb.OrderSide_SELL {
			price = s.fair + p.halfSpread
		}
		if price < 1 {
			return nil
		}
	}
	_, err := t.order(s.symbol, side, price, 1+rng.Int31n(p.depth), pb.TimeInForce_IOC)
	return err
}

type scenarioReport struct {
	trader *scenarioTrader
	report *pb.ExecutionReport
}

func (t *scenarioTrader) read(ctx context.Context, reports chan<- scenarioReport, failures chan<- error) {
	for {
		msg, err := readFramed(t.conn)
		if err != nil {
			select {
			case failures <- fmt.Errorf("%s read: %w", t.id, err):
			case <-ctx.Done():
			}
			return
		}
		if gatewayErr := msg.GetErrorMessage(); gatewayErr != nil {
			// Session errors (including rate limits) do not identify which
			// request was dropped. Continuing could strand a working quote.
			select {
			case failures <- fmt.Errorf("%s gateway error: %s", t.id, gatewayErr.GetErrorType()):
			case <-ctx.Done():
			}
			return
		}
		if rep := msg.GetExecutionReport(); rep != nil {
			select {
			case reports <- scenarioReport{t, rep}:
			case <-ctx.Done():
				return
			}
		}
	}
}

func runScenario(ctx context.Context, cfg connectionConfig, markets []scenarioMarket, profile scenarioProfile, roles []string, seed int64, duration time.Duration) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	reports := make(chan scenarioReport, 256)
	failures := make(chan error, len(roles))
	traders := make([]*scenarioTrader, 0, len(roles))
	var runID [8]byte
	if _, err := cryptorand.Read(runID[:]); err != nil {
		return fmt.Errorf("create scenario identity: %w", err)
	}
	for i, role := range roles {
		id := fmt.Sprintf("%s-%03d-%x", role, i, runID)
		conn, err := connectAndLogonWithCleanup(cfg, id, fmt.Sprintf("sim-%x-%d", runID, i), role == makerRole)
		if err != nil {
			return fmt.Errorf("%s logon: %w", id, err)
		}
		defer conn.Close()
		trader := &scenarioTrader{id: id, role: role, conn: conn, books: make([]makerBook, len(markets))}
		traders = append(traders, trader)
		go trader.read(ctx, reports, failures)
	}
	fmt.Println("✅ All participants connected")
	rng := rand.New(rand.NewSource(seed))
	start := time.Now()
	if deadline, ok := ctx.Deadline(); ok {
		if remaining := deadline.Sub(start); remaining < duration {
			duration = remaining
		}
		if duration <= 0 {
			return nil
		}
	}
	end := time.NewTimer(duration)
	defer end.Stop()
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	step := 0
	for {
		select {
		case <-ctx.Done():
			if ctx.Err() == context.DeadlineExceeded {
				return nil
			}
			return ctx.Err()
		case <-end.C:
			return nil
		case err := <-failures:
			return err
		case event := <-reports:
			for i := range markets {
				s := &markets[i]
				if s.symbol != event.report.Symbol {
					continue
				}
				if event.report.ExecutionType == pb.ExecutionType_EXEC_FILLED && event.report.ExecutedQuantity > 0 {
					s.observe(event.report.ExecutionPrice)
				}
				if event.trader.role == makerRole {
					event.trader.books[i].report(event.report, time.Now())
				}
				break
			}
		case now := <-ticker.C:
			step++
			progress := float64(now.Sub(start)) / float64(duration)
			for i := range markets {
				s := &markets[i]
				noise := int64(rng.NormFloat64() * float64(profile.volatility))
				s.fair = max(int64(1), s.open+noise+profile.offset(progress))
				// Send takers first so they can interact with pre-shock liquidity.
				for j, trader := range traders {
					if trader.role != makerRole && (step+j)%4 == 0 {
						if err := trader.take(s, profile, rng); err != nil {
							return err
						}
					}
				}
				for _, trader := range traders {
					if trader.role != makerRole {
						continue
					}
					b := &trader.books[i]
					bid, ask := b.prices(s.fair, profile.halfSpread, profile.depth, now)
					if err := trader.quote(s.symbol, &b.bid, pb.OrderSide_BUY, bid, profile.depth); err != nil {
						return err
					}
					if err := trader.quote(s.symbol, &b.ask, pb.OrderSide_SELL, ask, profile.depth); err != nil {
						return err
					}
				}
			}
		}
	}
}
