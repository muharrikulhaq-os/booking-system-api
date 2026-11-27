package service

import (
	"context"
	"testing"
	"time"

	"booking-system-api/internal/repository"
)

// Halaman Riwayat Booking menampilkan keperluan, jemput → tujuan, dan
// penumpang per baris - penumpang diambil SEKALI untuk seluruh halaman.
type historyFake struct {
	repository.ExtendedQuerier
	rows         []repository.BookingHistoryRow
	passengerIDs [][]int32
}

func (f *historyFake) ListBookingHistory(ctx context.Context, _ repository.BookingHistoryFilter, _, _ int32) ([]repository.BookingHistoryRow, error) {
	return f.rows, nil
}
func (f *historyFake) CountBookingHistory(ctx context.Context, _ repository.BookingHistoryFilter) (int64, error) {
	return int64(len(f.rows)), nil
}
func (f *historyFake) HistoryPassengers(ctx context.Context, ids []int32) ([]repository.HistoryRecord, error) {
	f.passengerIDs = append(f.passengerIDs, ids)
	return []repository.HistoryRecord{
		{BookingID: 7, Values: []any{"Budi", "Karyawan", "123", "IT", "08", ""}},
		{BookingID: 7, Values: []any{"Pak Tamu", "Tamu", "", "", "", "PT X"}},
	}, nil
}

func TestHistoryListIncludesPurposeDestinationPassengers(t *testing.T) {
	start := time.Date(2026, 11, 27, 2, 0, 0, 0, time.UTC)
	f := &historyFake{rows: []repository.BookingHistoryRow{
		{ID: 7, Purpose: "Rapat vendor", PickupLocation: "Kantor", Destination: "Cilegon", StartDate: start, EndDate: start},
		{ID: 8, Purpose: "Rapat", StartDate: start, EndDate: start},
	}}
	s := &BookingService{q: f}

	out, total, err := s.History(context.Background(), repository.BookingHistoryFilter{}, 1, 20)
	if err != nil {
		t.Fatal(err)
	}
	if total != 2 || len(out) != 2 {
		t.Fatalf("total=%d len=%d", total, len(out))
	}
	if len(f.passengerIDs) != 1 || len(f.passengerIDs[0]) != 2 {
		t.Fatalf("penumpang harus diambil sekali untuk semua baris, got %v", f.passengerIDs)
	}
	first := out[0]
	if first["purpose"] != "Rapat vendor" || first["pickupLocation"] != "Kantor" || first["destination"] != "Cilegon" {
		t.Fatalf("keperluan/lokasi salah: %v", first)
	}
	ps := first["passengers"].([]map[string]any)
	if len(ps) != 2 || ps[0]["name"] != "Budi" || ps[0]["isGuest"] != false || ps[1]["isGuest"] != true {
		t.Fatalf("penumpang salah: %v", ps)
	}
	// Tanpa penumpang → array kosong (bukan null) supaya web cukup .map.
	if ps2 := out[1]["passengers"].([]map[string]any); ps2 == nil || len(ps2) != 0 {
		t.Fatalf("baris tanpa penumpang harus [], got %#v", out[1]["passengers"])
	}
}
