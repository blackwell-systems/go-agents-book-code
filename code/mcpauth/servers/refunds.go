package servers

import (
	"context"
	"fmt"
	"strings"
	"sync"

	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// tag::refund-scopes[]

// RefundScopes are the scopes the refunds service defines: looking an
// order up needs refunds:read, and paying money back needs
// refunds:write as well.
var RefundScopes = map[string][]string{
	"order_lookup": {"refunds:read"},
	"refund":       {"refunds:read", "refunds:write"},
}

// end::refund-scopes[]

// An Order is what the refunds service knows of one order, in cents.
type Order struct {
	Paid, Refunded int
}

// Orders is the refunds service's store: order ID to order.
type Orders struct {
	mu     sync.Mutex
	orders map[string]*Order
}

// NewOrders returns a store holding orders, which it copies.
func NewOrders(orders map[string]Order) *Orders {
	o := &Orders{orders: map[string]*Order{}}
	for id, ord := range orders {
		o.orders[id] = &ord
	}
	return o
}

// Get returns a copy of order id.
func (o *Orders) Get(id string) (Order, bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	ord, ok := o.orders[id]
	if !ok {
		return Order{}, false
	}
	return *ord, true
}

func (o *Orders) refund(id string, cents int) (Order, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	ord, ok := o.orders[id]
	switch {
	case !ok:
		return Order{}, fmt.Errorf("no order %s", id)
	case cents <= 0 || cents > ord.Paid-ord.Refunded:
		return Order{}, fmt.Errorf("can't refund %s of the %s left on %s",
			dollars(cents), dollars(ord.Paid-ord.Refunded), id)
	}
	ord.Refunded += cents
	return *ord, nil
}

type lookupArgs struct {
	Order string `json:"order" jsonschema:"the order ID, such as A-1001"`
}

type refundArgs struct {
	Order  string `json:"order" jsonschema:"the order ID"`
	Cents  int    `json:"cents" jsonschema:"the amount to pay back, in cents"`
	Reason string `json:"reason" jsonschema:"why, in a line"`
}

// tag::refunds[]

// Refunds is the refunds service's MCP server. Its refund tool says
// who the money went back for and who asked, from the token: the user
// is the subject, and the actors are the gateway and the agent behind
// it, which the authorization server recorded at the exchange.
func Refunds(orders *Orders) *mcp.Server {
	s := mcp.NewServer(&mcp.Implementation{Name: "refunds",
		Version: "0.1"}, nil)
	mcp.AddTool(s, &mcp.Tool{Name: "order_lookup",
		Description: "Show what an order cost and how much was refunded.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true}},
		func(_ context.Context, _ *mcp.CallToolRequest,
			a lookupArgs) (*mcp.CallToolResult, any, error) {
			o, ok := orders.Get(a.Order)
			if !ok {
				return text("no order " + a.Order), nil, nil
			}
			return text(fmt.Sprintf("%s: paid %s, refunded %s", a.Order,
				dollars(o.Paid), dollars(o.Refunded))), nil, nil
		})
	mcp.AddTool(s, &mcp.Tool{Name: "refund",
		Description: "Pay back part or all of an order."},
		func(ctx context.Context, _ *mcp.CallToolRequest,
			a refundArgs) (*mcp.CallToolResult, any, error) {
			o, err := orders.refund(a.Order, a.Cents)
			if err != nil {
				return nil, nil, fmt.Errorf("refund: %w", err)
			}
			info := auth.TokenInfoFromContext(ctx)
			actors, _ := info.Extra["actors"].([]string)
			return text(fmt.Sprintf("refunded %s on %s (%s left) for %s,"+
				" asked by %s", dollars(a.Cents), a.Order,
				dollars(o.Paid-o.Refunded), info.UserID,
				strings.Join(actors, " for "))), nil, nil
		})
	return s
}

// end::refunds[]

func dollars(cents int) string {
	return fmt.Sprintf("$%d.%02d", cents/100, cents%100)
}
