package service

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"booking-system-api/internal/repository"
	"booking-system-api/internal/util"
)

// Alihkan & Setujui: booking PENDING (pemohon user 100) meminta mobil BYD
// (vehicle 10 / resource 501) dengan supir 1. BYD sudah dipakai booking lain
// yang disetujui di jam yang sama. Admin (user 9) mengalihkan ke Avanza
// (vehicle 20 / resource 502, tanpa supir tetap) dengan supir 2.
type reassignFake struct {
	repository.ExtendedQuerier
	booking   repository.GetBookingByIDRow
	vehicles  map[int32]repository.GetVehicleByIDRow
	drivers   map[int32]repository.GetDriverByIDRow
	busyVeh   map[int32]bool // kendaraan yang bentrok di jam booking
	busyDrv   map[int32]bool // supir yang bentrok di jam booking
	assigned  *[2]int32      // supir, kendaraan yang dipasang
	approved  bool
	audits    []string
	approvals int
}

func newReassignFake() *reassignFake {
	start := time.Date(2026, 11, 24, 2, 0, 0, 0, time.UTC)
	return &reassignFake{
		booking: repository.GetBookingByIDRow{
			ID: 5, UserId: 100, Status: repository.BookingStatusPENDING,
			ResourceType: repository.ResourceTypeVEHICLE, ResourceId: 501, ResourceName: "BYD M6",
			StartDate: start, EndDate: start.Add(3 * time.Hour), PassengerCount: 2,
			AssignedDriverId:  sql.NullInt32{Int32: 1, Valid: true},
			AssignedVehicleId: sql.NullInt32{Int32: 10, Valid: true},
		},
		vehicles: map[int32]repository.GetVehicleByIDRow{
			10: {ID: 10, ResourceId: 501, ResourceName: "BYD M6", Capacity: 6, ResourceStatus: repository.ResourceStatusAVAILABLE},
			20: {ID: 20, ResourceId: 502, ResourceName: "Avanza", Capacity: 7, ResourceStatus: repository.ResourceStatusAVAILABLE},
		},
		drivers: map[int32]repository.GetDriverByIDRow{
			1: {ID: 1, UserId: 11, UserName: "Hasiri", IsActive: true, UserIsActive: true},
			2: {ID: 2, UserId: 22, UserName: "Suyamto", IsActive: true, UserIsActive: true},
		},
		busyVeh: map[int32]bool{10: true},
		busyDrv: map[int32]bool{},
	}
}

func (f *reassignFake) GetBookingByID(ctx context.Context, id int32) (repository.GetBookingByIDRow, error) {
	return f.booking, nil
}
func (f *reassignFake) GetDriverByID(ctx context.Context, id int32) (repository.GetDriverByIDRow, error) {
	d, ok := f.drivers[id]
	if !ok {
		return d, sql.ErrNoRows
	}
	return d, nil
}
func (f *reassignFake) GetVehicleByID(ctx context.Context, id int32) (repository.GetVehicleByIDRow, error) {
	v, ok := f.vehicles[id]
	if !ok {
		return v, sql.ErrNoRows
	}
	return v, nil
}
func (f *reassignFake) GetResourceByID(ctx context.Context, id int32) (repository.Resource, error) {
	return repository.Resource{ID: id, Status: repository.ResourceStatusAVAILABLE}, nil
}
func (f *reassignFake) CheckVehicleConflict(ctx context.Context, arg repository.CheckVehicleConflictParams) (int64, error) {
	if f.busyVeh[arg.AssignedVehicleId.Int32] {
		return 1, nil
	}
	return 0, nil
}
func (f *reassignFake) ListDriverConflictBookingIDs(ctx context.Context, driverID int32, start, end time.Time, excludeID int32) ([]int32, error) {
	if f.busyDrv[driverID] {
		return []int32{99}, nil
	}
	return nil, nil
}
func (f *reassignFake) GetBookingMerges(ctx context.Context, bookingID int32) ([]repository.BookingMergeInfoRow, error) {
	return nil, nil
}
func (f *reassignFake) CheckVehicleSpdConflict(ctx context.Context, arg repository.CheckVehicleSpdConflictParams) (int64, error) {
	return 0, nil
}
func (f *reassignFake) CheckDriverSpdConflict(ctx context.Context, arg repository.CheckDriverSpdConflictParams) (int64, error) {
	return 0, nil
}
func (f *reassignFake) CheckMaintenanceConflict(ctx context.Context, arg repository.CheckMaintenanceConflictParams) (int64, error) {
	return 0, nil
}
func (f *reassignFake) GetOverlappingPassengerCount(ctx context.Context, arg repository.GetOverlappingPassengerCountParams) (int32, error) {
	return 0, nil
}
func (f *reassignFake) GetVehicleCurrentAssignment(ctx context.Context, vehicleID int32) (repository.DriverAssignment, error) {
	return repository.DriverAssignment{}, sql.ErrNoRows
}
func (f *reassignFake) AssignVehicleAndUpdateResource(ctx context.Context, bookingID, driverID, vehicleID, vehicleResourceID int32) error {
	f.assigned = &[2]int32{driverID, vehicleID}
	return nil
}
func (f *reassignFake) ApproveBooking(ctx context.Context, arg repository.ApproveBookingParams) (repository.Booking, error) {
	f.approved = true
	return repository.Booking{ID: arg.ID}, nil
}
func (f *reassignFake) GetDriverHoldVehicleID(ctx context.Context, driverID int32) (int32, error) {
	return 0, sql.ErrNoRows
}
func (f *reassignFake) GetDriverCurrentAssignment(ctx context.Context, driverID int32) (repository.GetDriverCurrentAssignmentRow, error) {
	return repository.GetDriverCurrentAssignmentRow{}, sql.ErrNoRows
}
func (f *reassignFake) CreateApprovalLog(ctx context.Context, arg repository.CreateApprovalLogParams) (repository.ApprovalLog, error) {
	f.approvals++
	return repository.ApprovalLog{}, nil
}
func (f *reassignFake) CreateAuditLog(ctx context.Context, arg repository.CreateAuditLogParams) (repository.AuditLog, error) {
	f.audits = append(f.audits, arg.Action)
	return repository.AuditLog{}, nil
}

func i32(v int32) *int32 { return &v }

func TestApprove_PlainStillBlockedByOldVehicleConflict(t *testing.T) {
	// Tanpa pengganti: aturan lama tetap - BYD bentrok → 409.
	f := newReassignFake()
	s := &BookingService{q: f}
	_, err := s.Approve(context.Background(), 5, ApproveBookingRequest{}, AuditActor{UserID: 9})
	if !errors.Is(err, util.ErrConflict) {
		t.Fatalf("approve biasa dengan kendaraan bentrok: mau 409, dapat %v", err)
	}
	if f.approved {
		t.Error("booking tidak boleh disetujui")
	}
}

func TestApprove_ReassignSkipsOldConflictingVehicle(t *testing.T) {
	// Kasus lapangan: BYD bentrok, dialihkan ke Avanza + Suyamto yang kosong.
	f := newReassignFake()
	s := &BookingService{q: f}
	_, err := s.Approve(context.Background(), 5,
		ApproveBookingRequest{Note: "BYD bentrok", DriverID: i32(2), VehicleID: i32(20)}, AuditActor{UserID: 9})
	if err != nil {
		t.Fatalf("alihkan & setujui ke pasangan kosong harus berhasil, dapat %v", err)
	}
	if f.assigned == nil || f.assigned[0] != 2 || f.assigned[1] != 20 {
		t.Errorf("penugasan = %v, mau supir 2 + kendaraan 20", f.assigned)
	}
	if !f.approved || f.approvals != 1 {
		t.Errorf("disetujui=%v, approval log=%d", f.approved, f.approvals)
	}
	if len(f.audits) != 2 || f.audits[0] != "ASSIGN" || f.audits[1] != "APPROVE" {
		t.Errorf("timeline = %v, mau [ASSIGN APPROVE]", f.audits)
	}
}

func TestApprove_ReassignRejectsBusyReplacement(t *testing.T) {
	cases := map[string]func(f *reassignFake){
		"kendaraan pengganti bentrok": func(f *reassignFake) { f.busyVeh[20] = true },
		"supir pengganti bentrok":     func(f *reassignFake) { f.busyDrv[2] = true },
		"kendaraan pengganti nonaktif": func(f *reassignFake) {
			v := f.vehicles[20]
			v.ResourceStatus = repository.ResourceStatusINACTIVE
			f.vehicles[20] = v
		},
		"supir pengganti nonaktif": func(f *reassignFake) {
			d := f.drivers[2]
			d.UserIsActive = false
			f.drivers[2] = d
		},
	}
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			f := newReassignFake()
			setup(f)
			s := &BookingService{q: f}
			_, err := s.Approve(context.Background(), 5,
				ApproveBookingRequest{DriverID: i32(2), VehicleID: i32(20)}, AuditActor{UserID: 9})
			if err == nil {
				t.Fatal("harus ditolak")
			}
			// Gagal = tidak ada yang berubah: tetap PENDING dengan pasangan lama.
			if f.assigned != nil || f.approved {
				t.Errorf("tidak boleh ada perubahan: assigned=%v approved=%v", f.assigned, f.approved)
			}
		})
	}
}

func TestApprove_ReassignNeedsBothAndVehicleBooking(t *testing.T) {
	f := newReassignFake()
	s := &BookingService{q: f}
	if _, err := s.Approve(context.Background(), 5,
		ApproveBookingRequest{DriverID: i32(2)}, AuditActor{UserID: 9}); !errors.Is(err, util.ErrBadRequest) {
		t.Errorf("hanya supir: mau 400, dapat %v", err)
	}
	f.booking.ResourceType = repository.ResourceTypeROOM
	if _, err := s.Approve(context.Background(), 5,
		ApproveBookingRequest{DriverID: i32(2), VehicleID: i32(20)}, AuditActor{UserID: 9}); !errors.Is(err, util.ErrBadRequest) {
		t.Errorf("booking ruangan: mau 400, dapat %v", err)
	}
	if f.assigned != nil || f.approved {
		t.Error("tidak boleh ada perubahan")
	}
}

func TestApprove_ReassignStillRefusesSelfApproval(t *testing.T) {
	f := newReassignFake()
	s := &BookingService{q: f}
	_, err := s.Approve(context.Background(), 5,
		ApproveBookingRequest{DriverID: i32(2), VehicleID: i32(20)}, AuditActor{UserID: 100})
	if !errors.Is(err, util.ErrSelfApproval) {
		t.Fatalf("mau ErrSelfApproval, dapat %v", err)
	}
}

// ── Notifikasi Alihkan & Setujui ─────────────────────────────────────────

func TestAssignNotices_ApprovedBothSwapped(t *testing.T) {
	// P di mobil A → R di mobil B (milik Q), sekaligus disetujui.
	c := withPrevDriver(withNewDriver(baseChange(), 2, 22, "R"), 1, 11, "P")
	c.prevVehicle, c.prevVehicleAssigned, c.newVehicle = &carA, true, carB
	c.approved = true
	got := byUser(t, c.notices())
	expectRecipients(t, got, 100, 22, 11, 33)
	expectNotice(t, got, 100, "BOOKING_APPROVED", "Booking disetujui & dialihkan", "ke Innova (B 2 BB) dengan supir R")
	expectNotice(t, got, 22, "NEW_BOOKING", "Booking disetujui", "disetujui, Anda bertugas", "menggantikan P", "milik Q")
	expectNotice(t, got, 11, notifAssignmentReleased, "dialihkan ke R")
	expectNotice(t, got, 33, notifVehicleLent, "dikemudikan R")
}

func TestAssignNotices_ApprovedCarSwappedSameDriver(t *testing.T) {
	c := withPrevDriver(withNewDriver(baseChange(), 2, 22, "R"), 2, 22, "R")
	c.prevVehicle, c.prevVehicleAssigned, c.newVehicle = &carC, true, carD
	c.approved = true
	got := byUser(t, c.notices())
	expectRecipients(t, got, 100, 22, 44)
	expectNotice(t, got, 100, "BOOKING_APPROVED", "kendaraan dari Xenia (B 3 CC) ke Hiace (B 4 DD)", "Supir: R")
	expectNotice(t, got, 22, "NEW_BOOKING", "disetujui, Anda bertugas", "Mobil dialihkan dari Xenia (B 3 CC) ke Hiace (B 4 DD)")
	expectNotice(t, got, 44, notifVehicleLent, "batal dipakai")
}

func TestAssignNotices_ApprovedNoChange(t *testing.T) {
	// Pasangan yang sama dikirim ulang: kabar persetujuan biasa saja.
	c := withPrevDriver(withNewDriver(baseChange(), 2, 22, "R"), 2, 22, "R")
	c.prevVehicle, c.prevVehicleAssigned, c.newVehicle = &carD, true, carD
	c.approved = true
	got := byUser(t, c.notices())
	expectRecipients(t, got, 100, 22)
	expectNotice(t, got, 100, "BOOKING_APPROVED", "Booking disetujui", "telah disetujui")
	expectNotice(t, got, 22, "NEW_BOOKING", "disetujui, Anda bertugas")
}
