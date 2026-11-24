package service

import (
	"context"
	"database/sql"
	"errors"

	"booking-system-api/internal/repository"
	"booking-system-api/internal/util"
)

// Alihkan & Setujui (booking kendaraan) dalam SATU permintaan.
//
// Dulu web & mobile memanggil approve lalu assign-vehicle. Approve memeriksa
// kendaraan LAMA, padahal justru itu yang mau diganti karena bentrok - jadi
// booking yang bentrok tidak pernah bisa dialihkan ("kendaraan ini sudah
// dipakai booking lain yang bentrok jadwalnya"). Kini approve menerima
// driverId + vehicleId: yang diperiksa adalah pasangan BARU (aturan sama
// dengan Tugaskan), lalu penugasan & persetujuan ditulis dalam satu
// transaksi - gagal di tengah tidak meninggalkan booking setengah jadi.

// validateAssignment memeriksa supir + kendaraan yang akan dipasang ke
// booking b: supir aktif, kendaraan tidak nonaktif, tidak bentrok jadwal
// (jam), SPD (hari), dan maintenance. Dipakai Tugaskan dan Alihkan & Setujui.
func (s *BookingService) validateAssignment(ctx context.Context, b repository.GetBookingByIDRow,
	driverID, vehicleID int32) (repository.GetDriverByIDRow, repository.GetVehicleByIDRow, error) {
	var vehicle repository.GetVehicleByIDRow
	// Dua flag aktif yang harus sama-sama benar - lihat catatan di
	// ListAvailableDrivers. Sebelumnya hanya driver.IsActive yang dicek, jadi
	// supir yang akunnya dinonaktifkan dari menu Pengguna masih bisa ditugaskan.
	driver, err := s.q.GetDriverByID(ctx, driverID)
	if err != nil || !driver.IsActive || !driver.UserIsActive {
		return driver, vehicle, util.NewError(404, "supir aktif tidak ditemukan", util.ErrNotFound)
	}

	vehicle, err = s.q.GetVehicleByID(ctx, vehicleID)
	if err != nil {
		return driver, vehicle, util.NewError(404, "vehicle not found", util.ErrNotFound)
	}
	// Dulu hanya dicegah UI (dropdown cuma berisi AVAILABLE); kini dropdown
	// menampilkan semua kendaraan, jadi backend yang menolak (lihat AssignOptions).
	if vehicle.ResourceStatus == repository.ResourceStatusINACTIVE {
		return driver, vehicle, util.NewError(409, "kendaraan ini nonaktif", util.ErrConflict)
	}

	count, _ := s.q.CheckVehicleConflict(ctx, repository.CheckVehicleConflictParams{
		AssignedVehicleId: sql.NullInt32{Int32: vehicleID, Valid: true},
		CheckStart:        b.StartDate,
		CheckEnd:          b.EndDate,
		ExcludeID:         b.ID,
	})
	if count > 0 {
		return driver, vehicle, util.NewError(409, "vehicle is already assigned to another booking in this period", util.ErrConflict)
	}
	if dc, derr := s.hasDriverConflict(ctx, driverID, b); derr == nil && dc {
		return driver, vehicle, util.NewError(409, "supir ini sudah ditugaskan di booking lain yang bentrok jadwalnya", util.ErrConflict)
	}

	// SPD day-exclusivity - lihat vehicleSpdConflict/driverSpdConflict.
	// Cek terpisah dari CheckVehicleConflict di atas karena itu jam-presisi
	// (tidak akan menangkap SPD yang jamnya beda tapi harinya sama).
	if vc, cerr := s.vehicleSpdConflict(ctx, vehicleID, b.BookingType, b.StartDate, b.EndDate, b.ID); cerr == nil && vc {
		return driver, vehicle, util.NewError(409, "kendaraan ini sedang bertugas SPD pada tanggal tersebut", util.ErrConflict)
	}
	if dc, cerr := s.driverSpdConflict(ctx, driverID, b.BookingType, b.StartDate, b.EndDate, b.ID); cerr == nil && dc {
		return driver, vehicle, util.NewError(409, "supir ini sedang bertugas SPD pada tanggal tersebut", util.ErrConflict)
	}

	// Jadwal maintenance kendaraan pengganti - lihat catatan di Create().
	if mc, merr := s.q.CheckMaintenanceConflict(ctx, repository.CheckMaintenanceConflictParams{
		VehicleID: vehicleID, CheckStart: b.StartDate, CheckEnd: b.EndDate,
	}); merr == nil && mc > 0 {
		return driver, vehicle, util.NewError(409, "kendaraan ini sedang/akan menjalani maintenance pada tanggal tersebut", util.ErrConflict)
	}
	return driver, vehicle, nil
}

// vehicleHolder: supir yang sedang memegang kendaraan (booking aktifnya).
func (s *BookingService) vehicleHolder(ctx context.Context, vehicleID int32) sql.NullInt32 {
	if h, err := s.q.GetVehicleCurrentAssignment(ctx, vehicleID); err == nil {
		return sql.NullInt32{Int32: h.DriverId, Valid: true}
	}
	return sql.NullInt32{}
}

// wantsReassign: permintaan approve membawa supir/kendaraan pengganti.
func (r ApproveBookingRequest) wantsReassign() bool {
	return r.DriverID != nil || r.VehicleID != nil
}

// approveWithReassign memasang supir + kendaraan pengganti lalu menyetujui
// booking PENDING b. Pemeriksaan approve untuk kendaraan/supir LAMA sengaja
// dilewati - keduanya diganti. "Dipegang supir lain" juga tidak menghalangi,
// sama dengan Tugaskan: pegangan ikut berpindah (syncDriverHolds).
func (s *BookingService) approveWithReassign(ctx context.Context, b repository.GetBookingByIDRow,
	req ApproveBookingRequest, actor AuditActor) (ApproveBookingResponse, error) {
	if b.ResourceType != repository.ResourceTypeVEHICLE {
		return ApproveBookingResponse{}, util.NewError(400,
			"pengalihan supir & kendaraan hanya untuk booking kendaraan", util.ErrBadRequest)
	}
	if req.DriverID == nil || req.VehicleID == nil || *req.DriverID <= 0 || *req.VehicleID <= 0 {
		return ApproveBookingResponse{}, util.NewError(400,
			"supir dan kendaraan pengganti harus dipilih keduanya", util.ErrBadRequest)
	}
	driverID, vehicleID := *req.DriverID, *req.VehicleID

	driver, vehicle, err := s.validateAssignment(ctx, b, driverID, vehicleID)
	if err != nil {
		return ApproveBookingResponse{}, err
	}

	warningMsg := ""
	overlapCount, _ := s.q.GetOverlappingPassengerCount(ctx, repository.GetOverlappingPassengerCountParams{
		AssignedVehicleId: sql.NullInt32{Int32: vehicleID, Valid: true},
		CheckStart:        b.StartDate,
		CheckEnd:          b.EndDate,
		ExcludeID:         b.ID,
	})
	if int(overlapCount)+int(b.PassengerCount) > int(vehicle.Capacity) {
		warningMsg = "Warning: Vehicle capacity overload! (Remaining capacity is negative). Please substitute vehicle if needed."
	}

	newVehicleHolder := s.vehicleHolder(ctx, vehicleID)
	approverID := actor.UserID

	// Penugasan + persetujuan: satu transaksi. ApproveBooking bersyarat
	// status PENDING - admin lain yang lebih dulu memutuskan membatalkan
	// penugasan ini juga (AP-12).
	write := func(q repository.ExtendedQuerier) error {
		if err := q.AssignVehicleAndUpdateResource(ctx, b.ID, driverID, vehicleID, vehicle.ResourceId); err != nil {
			return err
		}
		_, err := q.ApproveBooking(ctx, repository.ApproveBookingParams{
			ID:           b.ID,
			ApprovedById: sql.NullInt32{Int32: approverID, Valid: true},
		})
		if errors.Is(err, sql.ErrNoRows) {
			return util.ErrBookingNotPending
		}
		return err
	}
	if s.db == nil { // unit test (mock querier)
		err = write(s.q)
	} else {
		err = withTx(ctx, s.db, func(q *repository.Queries) error { return write(q) })
	}
	if err != nil {
		return ApproveBookingResponse{}, err
	}

	// Supir lama dilepas / pindah ke booking aktif berikutnya; supir baru
	// memegang kendaraan ini.
	syncDriverHolds(ctx, s.q, b.AssignedDriverId, sql.NullInt32{Int32: driverID, Valid: true})

	_, _ = s.q.CreateApprovalLog(ctx, repository.CreateApprovalLogParams{
		BookingId:  b.ID,
		ApproverId: approverID,
		Action:     repository.ApprovalActionAPPROVED,
		Note:       sql.NullString{String: req.Note, Valid: req.Note != ""},
	})
	assignDesc := "Supir dan kendaraan ditugaskan ke booking"
	if vehicle.ResourceId != b.ResourceId {
		assignDesc = "Kendaraan dialihkan: resource diperbarui dari permintaan awal"
	}
	logAudit(ctx, s.q, actor, "ASSIGN", "Booking", b.ID, assignDesc)
	approveDesc := "Booking disetujui"
	if req.Note != "" {
		approveDesc += ": " + req.Note
	}
	logAudit(ctx, s.q, actor, "APPROVE", "Booking", b.ID, approveDesc)

	full, _ := s.q.GetBookingByID(ctx, b.ID)

	// Pemohon, supir baru, supir yang diganti & pemilik mobil: satu pesan
	// masing-masing (persetujuan + pengalihan digabung).
	s.notifyAssignment(ctx, b, full, driver, vehicle.ID, newVehicleHolder, true)
	if s.notif != nil {
		s.notifyPassengers(ctx, full.ID, "BOOKING_APPROVED", "Perjalanan disetujui",
			"Perjalanan yang Anda ikuti disetujui: "+bookingLabel(full)+".")
	}

	return ApproveBookingResponse{
		Data:    serializeBookingByID(full),
		Warning: warningMsg,
	}, nil
}
