package core

import (
	"context"
	"testing"
)

// Each reservation gets its own receipt, even on a shared context, and its
// settlement runs once with that receipt after the context is cancelled.
func TestReserveBackgroundSettlesItsOwnReceiptOnce(t *testing.T) {
	type call struct {
		receipt *BackgroundReceipt
		n       int64
	}
	var calls []call
	parent, cancel := context.WithCancel(context.Background())
	ctx := WithBackgroundBudget(parent, func(ctx context.Context, _, _ string, n int64) error {
		if n < 0 && ctx.Err() != nil {
			t.Error("settlement ran on a cancelled context")
		}
		r := BackgroundReceiptFrom(ctx)
		if n > 0 {
			r.Charged("day", "bytes", n)
		}
		calls = append(calls, call{r, n})
		return nil
	})
	first, err := ReserveBackground(ctx, "bytes", "usenet", 100)
	if err != nil {
		t.Fatal(err)
	}
	second, err := ReserveBackground(ctx, "bytes", "usenet", 60)
	if err != nil {
		t.Fatal(err)
	}
	if BackgroundReceiptFrom(ctx) != nil {
		t.Fatal("the caller's context gained a receipt")
	}
	cancel()
	first(20)
	first(0)
	second(60)
	if len(calls) != 3 || calls[0].receipt == nil || calls[0].receipt == calls[1].receipt {
		t.Fatalf("calls = %+v, want two spends with distinct receipts and one settlement", calls)
	}
	if calls[2].receipt != calls[0].receipt || calls[2].n != -80 {
		t.Fatalf("settlement = %+v, want -80 on the first reservation's receipt", calls[2])
	}
	if day, units, ok := calls[0].receipt.Refund("bytes", 500); !ok || day != "day" || units != 100 {
		t.Fatalf("refund = %q %d %v, want the 100 charged on day", day, units, ok)
	}
	if _, units, ok := calls[0].receipt.Refund("bytes", 1); !ok || units != 0 {
		t.Fatalf("second refund = %d %v, want nothing left", units, ok)
	}
}

func TestReserveBackgroundWithoutBudgetOrCharge(t *testing.T) {
	settle, err := ReserveBackground(context.Background(), "bytes", "usenet", 100)
	if err != nil || settle == nil {
		t.Fatalf("no budget: %v", err)
	}
	settle(0)
	var r *BackgroundReceipt
	r.Charged("day", "bytes", 1)
	if _, _, ok := r.Refund("bytes", 1); ok {
		t.Fatal("nil receipt refunded")
	}
	if _, _, ok := (&BackgroundReceipt{}).Refund("bytes", 1); ok {
		t.Fatal("a receipt with no charge must leave the refund to the caller")
	}
	r = &BackgroundReceipt{}
	r.Charged("day", "grabs", 1)
	if _, _, ok := r.Refund("bytes", 1); ok {
		t.Fatal("a charge on another allowance refunded bytes")
	}
}

// A whole-request reservation settled unused runs each noted hand-back
// once, after cancellation too; a nil receipt ignores both calls.
func TestReceiptHandsBackUnusedRequestOnce(t *testing.T) {
	var nilReceipt *BackgroundReceipt
	nilReceipt.OnUnused(func() { t.Fatal("ran on a nil receipt") })
	if nilReceipt.TakeUnused() != nil {
		t.Fatal("nil receipt returned hand-backs")
	}
	ran := 0
	parent, cancel := context.WithCancel(context.Background())
	ctx := WithBackgroundBudget(parent, func(ctx context.Context, _, _ string, n int64) error {
		r := BackgroundReceiptFrom(ctx)
		if n > 0 {
			r.OnUnused(func() { ran++ })
			r.OnUnused(func() { ran += 10 })
			return nil
		}
		for _, fn := range r.TakeUnused() {
			fn()
		}
		return nil
	})
	settle, err := ReserveBackground(ctx, "grab", "idx", 1)
	if err != nil {
		t.Fatal(err)
	}
	cancel()
	settle(0)
	settle(0)
	if ran != 11 {
		t.Fatalf("hand-backs ran %d, want each once (11)", ran)
	}
	used, err := ReserveBackground(ctx, "grab", "idx", 1)
	if err != nil {
		t.Fatal(err)
	}
	used(1)
	if ran != 11 {
		t.Fatalf("a used request handed back: %d", ran)
	}
}
