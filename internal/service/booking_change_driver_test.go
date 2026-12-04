package service

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	"booking-system-api/internal/repository"
	"booking-system-api/internal/util"
)

// mergedFake = reassignFake yang booking-nya tergabung dengan booking lain.
type mergedFake struct{ *reassignFake }

func (f mergedFake) GetBookingMerges(ctx context.Context, bookingID int32) ([]repository.BookingMergeInfoRow, error) {
	return []repository.BookingMergeInfoRow{{}}, nil
}

// approvedWithDriver: booking disetujui, sudah dipegang supir 1 + Avanza (20).
func approvedWithDriver() *reassignFake {
	f := newReassignFake()
	f.booking.Status = repository.BookingStatusAPPROVED
	f.booking.ResourceId = 502
	f.booking.ResourceName = "Avanza"
	f.booking.AssignedVehicleId = sql.NullInt32{Int32: 20, Valid: true}
	f.booking.DriverName = sql.NullString{String: "Hasiri", Valid: true}
	f.busyVeh = map[int32]bool{}
	return f
}

// Admin mengganti supir booking yang SUDAH disetujui (belum dimulai).
func TestAssign_ChangeDriverWhileApproved(t *testing.T) {
	f := approvedWithDriver()
	s := &BookingService{q: f}
	if _, err := s.AssignVehicle(context.Background(), 5, AssignVehicleRequest{DriverID: 2, VehicleID: 20}, AuditActor{UserID: 9}); err != nil {
		t.Fatalf("ganti supir: %v", err)
	}
	if f.assigned == nil || f.assigned[0] != 2 {
		t.Fatalf("supir tidak diganti: %+v", f.assigned)
	}
}

// Setelah berjalan, supir tidak bisa diganti lagi.
func TestAssign_ChangeDriverBlockedOnceStarted(t *testing.T) {
	for _, st := range []repository.BookingStatus{
		repository.BookingStatusONGOING, repository.BookingStatusOVERDUE, repository.BookingStatusRETURNED,
	} {
		f := approvedWithDriver()
		f.booking.Status = st
		s := &BookingService{q: f}
		_, err := s.AssignVehicle(context.Background(), 5, AssignVehicleRequest{DriverID: 2, VehicleID: 20}, AuditActor{UserID: 9})
		if !errors.Is(err, util.ErrForbidden) || f.assigned != nil {
			t.Errorf("%s: err = %v, assigned = %+v", st, err, f.assigned)
		}
	}
}

// Supir & kendaraan sama persis → ditolak (tidak ada perubahan).
func TestAssign_ChangeDriverNoChange(t *testing.T) {
	f := approvedWithDriver()
	s := &BookingService{q: f}
	_, err := s.AssignVehicle(context.Background(), 5, AssignVehicleRequest{DriverID: 1, VehicleID: 20}, AuditActor{UserID: 9})
	if !errors.Is(err, util.ErrBadRequest) || f.assigned != nil {
		t.Errorf("err = %v, assigned = %+v", err, f.assigned)
	}
}

// Booking gabungan berbagi supir - tidak bisa diganti per booking.
func TestAssign_ChangeDriverBlockedForMerged(t *testing.T) {
	f := approvedWithDriver()
	s := &BookingService{q: mergedFake{f}}
	_, err := s.AssignVehicle(context.Background(), 5, AssignVehicleRequest{DriverID: 2, VehicleID: 20}, AuditActor{UserID: 9})
	if !errors.Is(err, util.ErrConflict) || f.assigned != nil {
		t.Errorf("err = %v, assigned = %+v", err, f.assigned)
	}
}
