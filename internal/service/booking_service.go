package service

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"strings"
	"time"

	"booking-system-api/internal/repository"
	"booking-system-api/internal/util"
)

type BookingService struct {
	q       repository.ExtendedQuerier
	db      *sql.DB // untuk transaksi; nil di unit test (mock querier)
	notif   *NotificationService
	publish Publisher
}

func NewBookingService(db *sql.DB, notif *NotificationService) *BookingService {
	return &BookingService{q: repository.New(db), db: db, notif: notif}
}

type CreateBookingRequest struct {
	ResourceID       int32      `json:"resourceId" validate:"required"`
	StartDate        time.Time  `json:"startDate"  validate:"required"`
	EndDate          time.Time  `json:"endDate"    validate:"required"`
	Purpose          string     `json:"purpose"    validate:"required"`
	PassengerCount   int32      `json:"passengerCount" validate:"required,min=1"`
	DriverID         *int32     `json:"driverId"`
	// BookingType: SPD (Surat Perintah Dinas / dinas resmi) atau NON_SPD
	// (pemakaian umum, dikenai perhitungan overtime bila melewati endDate).
	// Opsional — default NON_SPD bila tidak dikirim, supaya backward compatible.
	BookingType      string     `json:"bookingType" validate:"omitempty,oneof=SPD NON_SPD"`
	// Lokasi penjemputan & tujuan — khusus booking kendaraan (wajib di form
	// web/mobile; tetap opsional di API supaya aplikasi versi lama tidak
	// tertolak). Diabaikan untuk booking ruangan.
	PickupLocation   string     `json:"pickupLocation" validate:"omitempty,max=255"`
	Destination      string     `json:"destination"    validate:"omitempty,max=255"`
	// Karyawan yang ikut (booking kendaraan) — booking tetap satu atas nama
	// pemesan. Lihat passenger_service.go.
	PassengerIDs []int32 `json:"passengerIds"`
	// Tamu tanpa akun (nama, nomor HP, keterangan).
	Guests []GuestInput `json:"guests"`
}

type ApproveBookingRequest struct {
	Note string `json:"note"`
	// Alihkan & Setujui (kendaraan): supir + kendaraan pengganti, diisi
	// keduanya atau tidak sama sekali. Bila diisi, yang diperiksa pasangan
	// baru ini - bukan kendaraan/supir lama (lihat approveWithReassign).
	DriverID  *int32 `json:"driverId,omitempty"`
	VehicleID *int32 `json:"vehicleId,omitempty"`
}

// CancelBookingRequest - alasan pembatalan, tercatat di timeline (audit_logs)
// dan ikut di notifikasi. Web & mobile >= 1.0.3 mewajibkannya di form.
//
// SEMENTARA tidak wajib di API: aplikasi mobile lama (<= 1.0.2) membatalkan
// tanpa body. TODO: ketatkan (kosong → 400) setelah semua pengguna memakai
// mobile >= 1.0.3.
type CancelBookingRequest struct {
	Note string `json:"note"`
}

type RejectBookingRequest struct {
	Note string `json:"note" validate:"required"`
}

type AssignVehicleRequest struct {
	DriverID  int32 `json:"driverId"  validate:"required"`
	VehicleID int32 `json:"vehicleId" validate:"required"`
}

type SubstituteResourceRequest struct {
	ResourceID int32  `json:"resourceId" validate:"required"`
	Note       string `json:"note"`
}

type RateDriverRequest struct {
	Rating int16  `json:"rating" validate:"required,min=1,max=5"`
	Review string `json:"review"`
}

type MergeBookingRequest struct {
	TargetBookingID int32      `json:"targetBookingId" validate:"required"`
	Reason          string     `json:"reason"`
	StartDate       *time.Time `json:"startDate"` // optional: override merged time window start
	EndDate         *time.Time `json:"endDate"`   // optional: override merged time window end
	DriverID        *int32     `json:"driverId"`  // optional: choose a driver for the merged booking
}

func serializeBookingRow(b repository.ListBookingsRow) map[string]any {
	out := map[string]any{
		"id":          b.ID,
		"status":             string(b.Status),
		"purpose":            b.Purpose,
		"bookingType": string(b.BookingType),
		"pickupLocation": nullStr(b.PickupLocation),
		"destination":    nullStr(b.Destination),
		"passengerCount": b.PassengerCount,
		"user": map[string]any{
			"id": b.UserId, "name": b.UserName,
			"employeeId": b.EmployeeId, "department": b.DepartmentName,
		},
		"resource": map[string]any{
			"id": b.ResourceId, "name": b.ResourceName,
			"type": string(b.ResourceType), "status": string(b.ResourceStatus),
			"photoUrl": nullStr(b.ResourcePhotoUrl),
		},
		"startDate":       b.StartDate,
		"endDate":         b.EndDate,
		"approvedBy":      nil,
		"approvedAt":      nullTime(b.ApprovedAt),
		"assignedAt":      nullTime(b.AssignedAt),
		"returnedAt":      nullTime(b.ReturnedAt),
		"createdAt":       b.CreatedAt,
		"updatedAt":       b.UpdatedAt,
		"assignedDriver":  nil,
		"assignedVehicle": nil,
		"isReassigned":    b.OriginalResourceId.Valid,
		"originalResource": nil,
		"hasMergeSuggestion": b.HasMergeSuggestion,
		"mergedIntoId":    nil,               // booking ini digabung KE booking mana (sekunder)
		"mergeCount":      b.MergeCount,       // jumlah booking yang digabung ke booking ini (primary)
		"isMerged":        b.MergedIntoID.Valid || b.MergeCount > 0,
	}
	if b.OriginalResourceId.Valid && b.OriginalResourceName.Valid {
		out["originalResource"] = map[string]any{
			"id": b.OriginalResourceId.Int32, "name": b.OriginalResourceName.String,
		}
	}
	if b.MergedIntoID.Valid {
		out["mergedIntoId"] = b.MergedIntoID.Int32
	}
	if b.ApproverName.Valid {
		out["approvedBy"] = map[string]any{"id": b.ApprovedById.Int32, "name": b.ApproverName.String}
	}
	if b.DriverID.Valid {
		out["assignedDriver"] = map[string]any{
			"id": b.DriverID.Int32, "name": b.DriverName.String, "phoneNumber": b.DriverPhone.String,
		}
	}
	if b.VehicleID.Valid {
		out["assignedVehicle"] = map[string]any{
			"id": b.VehicleID.Int32, "plateNumber": b.PlateNumber.String,
			"brand": b.Brand.String, "model": b.Model.String, "capacity": b.Capacity.Int16,
		}
	}
	return out
}

func serializeBookingByID(b repository.GetBookingByIDRow) map[string]any {
	out := map[string]any{
		"id":          b.ID,
		"status":             string(b.Status),
		"purpose":            b.Purpose,
		"bookingType": string(b.BookingType),
		"pickupLocation": nullStr(b.PickupLocation),
		"destination":    nullStr(b.Destination),
		"passengerCount": b.PassengerCount,
		"user": map[string]any{
			"id": b.UserId, "name": b.UserName,
			"employeeId": b.EmployeeId, "department": b.DepartmentName,
		},
		"resource": map[string]any{
			"id": b.ResourceId, "name": b.ResourceName,
			"type": string(b.ResourceType), "status": string(b.ResourceStatus),
			"photoUrl": nullStr(b.ResourcePhotoUrl),
		},
		"startDate":        b.StartDate,
		"endDate":          b.EndDate,
		"approvedBy":       nil,
		"approvedAt":       nullTime(b.ApprovedAt),
		"assignedAt":       nullTime(b.AssignedAt),
		"returnedAt":       nullTime(b.ReturnedAt),
		"createdAt":        b.CreatedAt,
		"updatedAt":        b.UpdatedAt,
		"assignedDriver":   nil,
		"assignedVehicle":  nil,
		"isReassigned":     b.OriginalResourceId.Valid,
		"hasMergeSuggestion": b.HasMergeSuggestion,
		"originalResource": nil,
	}
	if b.ApproverName.Valid {
		out["approvedBy"] = map[string]any{"id": b.ApprovedById.Int32, "name": b.ApproverName.String}
	}
	if b.DriverID.Valid {
		out["assignedDriver"] = map[string]any{
			"id": b.DriverID.Int32, "name": b.DriverName.String, "phoneNumber": b.DriverPhone.String,
		}
	}
	if b.VehicleID.Valid {
		out["assignedVehicle"] = map[string]any{
			"id": b.VehicleID.Int32, "plateNumber": b.PlateNumber.String,
			"brand": b.Brand.String, "model": b.Model.String, "capacity": b.Capacity.Int16,
		}
	}
	if b.OriginalResourceId.Valid {
		orig := map[string]any{"id": b.OriginalResourceId.Int32}
		if b.OriginalResourceName.Valid {
			orig["name"] = b.OriginalResourceName.String
		}
		if b.OriginalResourceType.Valid {
			orig["type"] = string(b.OriginalResourceType.ResourceType)
		}
		out["originalResource"] = orig
	}
	// Odometer awal + lokasi + foto (diisi driver saat mulai perjalanan).
	out["odometerStart"] = nil
	out["startLocation"] = nil
	out["startPhotoUrl"] = nil
	if b.OdometerStart.Valid {
		out["odometerStart"] = b.OdometerStart.Int32
	}
	if b.StartLocation.Valid {
		out["startLocation"] = b.StartLocation.String
	}
	if b.StartPhotoUrl.Valid {
		out["startPhotoUrl"] = b.StartPhotoUrl.String
	}
	return out
}

func nullTime(n sql.NullTime) any {
	if n.Valid {
		return n.Time
	}
	return nil
}

func nullInt32(n sql.NullInt32) any {
	if n.Valid {
		return n.Int32
	}
	return nil
}

// sweepStaleBookings menjalankan ketiga auto-transisi berbasis waktu dan
// mencatat SETIAP perubahan ke audit_logs, supaya timeline aktivitas booking
// tidak "bolong": sebelumnya hanya OVERDUE yang dicatat, sedangkan EXPIRED
// dan IGNORED berubah status tanpa jejak sama sekali sehingga pemohon tidak
// bisa tahu kapan/kenapa bookingnya hangus. Tidak ada aktor manusia di sini
// (dipicu sistem saat ada yang membuka daftar booking), jadi userId/ip/
// userAgent memang sengaja dibiarkan NULL - itu penanda "aksi sistem".
func (s *BookingService) sweepStaleBookings(ctx context.Context) int {
	type sweep struct {
		rows   []repository.Booking
		action string
		desc   string
	}
	overdue, _ := s.q.MarkOverdueBookings(ctx) // ONGOING + endDate lewat → OVERDUE
	expired, _ := s.q.MarkExpiredBookings(ctx) // APPROVED + endDate lewat, tidak pernah dimulai → EXPIRED
	ignored, _ := s.q.MarkIgnoredBookings(ctx) // PENDING + endDate lewat, admin tidak merespons → IGNORED

	// Booking yang hangus tidak lagi aktif → supirnya dilepas (B4: dulu supir
	// tertahan "memegang" kendaraan selamanya setelah booking EXPIRED).
	var drivers []sql.NullInt32
	for _, b := range append(expired, ignored...) {
		drivers = append(drivers, b.AssignedDriverId)
	}
	syncDriverHolds(ctx, s.q, drivers...)
	s.notifySweptBookings(ctx, expired, ignored)

	// Jaring pengaman: kendaraan yang sedang di vendor (maintenance IN_PROGRESS)
	// tapi masih tercatat AVAILABLE → MAINTENANCE.
	promoteDueMaintenance(ctx, s.q, s.publish)

	total := 0
	for _, sw := range []sweep{
		{overdue, "OVERDUE", "Booking belum diselesaikan setelah waktu selesai terlewati"},
		{expired, "EXPIRED", "Booking hangus: sudah disetujui tapi tidak pernah dimulai sampai waktu selesai terlewati"},
		{ignored, "IGNORED", "Booking hangus: tidak ada respons admin sampai waktu selesai terlewati"},
	} {
		for _, b := range sw.rows {
			logAudit(ctx, s.q, AuditActor{}, sw.action, "Booking", b.ID, sw.desc)
			total++
		}
	}
	// Perubahan oleh sistem tidak lewat middleware DataChanged → siarkan
	// sendiri (B17). Supir yang dilepas ikut mengubah daftar supir/kendaraan.
	if total > 0 && s.publish != nil {
		s.publish(topicBooking, topicDriver, topicVehicle)
	}
	return total
}

func (s *BookingService) List(ctx context.Context,
	page, limit int,
	userID *int32,
	status *string,
	resourceID *int32,
	resourceType *string,
	driverID *int32,
	startFrom, endTo *time.Time,
	currentUserID int,
	currentRole string,
	search *string,
	sortBy, sortOrder string,
) ([]map[string]any, int64, error) {
	// Auto-transition stale bookings on every list call (lightweight)
	s.sweepStaleBookings(ctx)

	params := repository.ListBookingsParams{
		Limit:     int32(limit),
		Offset:    int32((page - 1) * limit),
		SortBy:    sortBy,
		SortOrder: sortOrder,
	}

	// Booking-scoped ke resource tertentu (resourceID != nil) berarti ini
	// query kalender ketersediaan, bukan "daftar booking saya" - semua
	// user boleh melihat SEMUA booking resource itu (siapa pakai, kapan),
	// terlepas dari role, supaya kalender benar-benar menunjukkan jadwal
	// penuh. Tanpa resourceID (halaman daftar booking biasa) restriksi
	// per-role tetap berlaku seperti sebelumnya.
	if resourceID == nil {
		switch currentRole {
		case "DRIVER":
			d, err := s.q.GetDriverByUserID(ctx, int32(currentUserID))
			if err != nil {
				params.UserID = sql.NullInt32{Int32: -1, Valid: true}
			} else {
				params.DriverID = sql.NullInt32{Int32: d.ID, Valid: true}
			}
		case "EMPLOYEE":
			params.UserID = sql.NullInt32{Int32: int32(currentUserID), Valid: true}
		case "ROOM_KEEPER":
			// Semua penjaga ruangan yang sama melihat booking yang sama.
			rk, err := s.q.GetRoomKeeperByUserID(ctx, int32(currentUserID))
			if err != nil {
				params.UserID = sql.NullInt32{Int32: -1, Valid: true}
			} else {
				params.RoomKeeperID = sql.NullInt32{Int32: rk.ID, Valid: true}
			}
		default:
			if userID != nil {
				params.UserID = sql.NullInt32{Int32: *userID, Valid: true}
			}
		}
	} else if userID != nil {
		// Kalender tetap boleh dipersempit eksplisit ke satu user kalau
		// caller memang memintanya (bukan otomatis dari role).
		params.UserID = sql.NullInt32{Int32: *userID, Valid: true}
	}

	if status != nil {
		params.Status = repository.NullBookingStatus{
			BookingStatus: repository.BookingStatus(*status), Valid: true,
		}
	}
	if resourceID != nil {
		params.ResourceID = sql.NullInt32{Int32: *resourceID, Valid: true}
	}
	if resourceType != nil {
		params.ResourceType = repository.NullResourceType{
			ResourceType: repository.ResourceType(*resourceType), Valid: true,
		}
	}
	if driverID != nil {
		params.DriverID = sql.NullInt32{Int32: *driverID, Valid: true}
	}
	if startFrom != nil {
		params.StartFrom = sql.NullTime{Time: *startFrom, Valid: true}
	}
	if endTo != nil {
		params.EndTo = sql.NullTime{Time: *endTo, Valid: true}
	}
	if search != nil {
		params.Search = sql.NullString{String: *search, Valid: true}
	}

	rows, err := s.q.ListBookings(ctx, params)
	if err != nil {
		return nil, 0, err
	}
	total, _ := s.q.CountBookings(ctx, repository.CountBookingsParams{
		UserID: params.UserID, Status: params.Status,
		ResourceID: params.ResourceID, ResourceType: params.ResourceType,
		DriverID: params.DriverID, StartFrom: params.StartFrom, EndTo: params.EndTo,
		Search: params.Search, RoomKeeperID: params.RoomKeeperID,
	})

	out := make([]map[string]any, len(rows))
	for i, r := range rows {
		out[i] = serializeBookingRow(r)
	}
	return out, total, nil
}

func (s *BookingService) GetByID(ctx context.Context, id int32, currentUserID int, currentRole string) (map[string]any, error) {
	// Detail tidak boleh menampilkan status basi (B17: dulu transisi hanya
	// jalan saat DAFTAR booking dibuka).
	s.sweepStaleBookings(ctx)
	b, err := s.q.GetBookingByID(ctx, id)
	if err != nil {
		return nil, util.ErrNotFound
	}
	if currentRole == "EMPLOYEE" && !employeeCanView(ctx, s.q, b, int32(currentUserID)) {
		return nil, util.ErrForbidden
	}
	if currentRole == "DRIVER" {
		d, err := s.q.GetDriverByUserID(ctx, int32(currentUserID))
		if err != nil || !b.AssignedDriverId.Valid || b.AssignedDriverId.Int32 != d.ID {
			return nil, util.ErrForbidden
		}
	}
	return s.GetByIDFor(ctx, b)
}

// GetByIDFor: isi detail booking (tanpa cek akses — pemanggil sudah memeriksa).
func (s *BookingService) GetByIDFor(ctx context.Context, b repository.GetBookingByIDRow) (map[string]any, error) {
	id := b.ID
	out := serializeBookingByID(b)
	// Kapan tombol Mulai boleh dipakai (setting mulai lebih awal).
	if b.Status == repository.BookingStatusAPPROVED {
		out["startableFrom"] = s.startableFrom(ctx, b)
	}
	s.attachOvertime(ctx, out, id)
	s.attachStartActor(ctx, out, id)
	// Nomor pemohon - supaya supir/admin bisa menelepon (mis. tidak bertemu
	// di titik jemput).
	if u, ok := out["user"].(map[string]any); ok {
		phone, _ := s.q.GetUserPhone(ctx, b.UserId)
		u["phoneNumber"] = phone
	}
	s.attachPassengers(ctx, out, b)
	s.attachRoomKeepers(ctx, out, b)
	return out, nil
}

// attachStartActor menambahkan "startedBy" {id,name} & "startedAt" - siapa
// yang menekan Mulai (supir/admin/penjaga ruangan) - untuk tab Keberangkatan,
// selaras dengan "Dikirim oleh" di laporan pengembalian. Null bila belum
// pernah dimulai / log-nya tidak ada.
func (s *BookingService) attachStartActor(ctx context.Context, out map[string]any, bookingID int32) {
	out["startedBy"] = nil
	out["startedAt"] = nil
	ids := []int32{bookingID}
	if merges, err := s.q.GetBookingMerges(ctx, bookingID); err == nil {
		for _, m := range merges {
			ids = append(ids, m.OtherBookingID)
		}
	}
	a, err := s.q.GetBookingStartActor(ctx, ids)
	if err != nil {
		return
	}
	out["startedAt"] = a.StartedAt
	if a.UserID.Valid {
		out["startedBy"] = map[string]any{"id": a.UserID.Int32, "name": a.Name.String}
	}
}

// attachOvertime merges the driver_overtimes record (if any) into a booking
// response map under the "overtime" key. No-op when the booking was never
// completed late (e.g. SPD bookings, or NON_SPD finished on time).
func (s *BookingService) attachOvertime(ctx context.Context, out map[string]any, bookingID int32) {
	ot, err := s.q.GetOvertimeByBooking(ctx, bookingID)
	if err != nil {
		out["overtime"] = nil
		return
	}
	out["overtime"] = map[string]any{
		"scheduledEndAt":  ot.ScheduledEndAt,
		"actualEndAt":     ot.ActualEndAt,
		"overtimeMinutes": ot.OvertimeMinutes,
	}
}

// Semua method yang mengubah state booking menerima AuditActor, bukan userID
// telanjang: selain "siapa", audit log juga perlu "dari mana" (IP + User-Agent)
// supaya riwayat aktivitas booking bisa dipakai menelusuri perangkat pelaku,
// sama seperti CRUD data master. userID lokal di bawah cuma alias supaya body
// method tidak perlu diubah.
func (s *BookingService) Create(ctx context.Context, req CreateBookingRequest, actor AuditActor) (map[string]any, error) {
	userID := int(actor.UserID)
	if !req.EndDate.After(req.StartDate) {
		return nil, util.ErrInvalidDateRange
	}
	// Tanggal lampau ditolak (B15); toleransi kecil untuk jeda mengisi form.
	if req.StartDate.Before(time.Now().Add(-bookingStartGrace)) {
		return nil, util.NewError(400, "waktu mulai booking sudah lewat - pilih waktu mulai dari sekarang", util.ErrBadRequest)
	}

	resource, err := s.q.GetResourceByID(ctx, req.ResourceID)
	if err != nil {
		return nil, util.ErrNotFound
	}
	if resource.Status == repository.ResourceStatusMAINTENANCE {
		return nil, util.NewError(409, "resource is currently under maintenance", util.ErrConflict)
	}
	if err := s.checkResourceBookable(ctx, req.ResourceID); err != nil {
		return nil, err
	}
	if resource.Type == repository.ResourceTypeROOM {
		if err := requireRoomHasKeeper(ctx, s.q, req.ResourceID); err != nil {
			return nil, err
		}
	}

	var driverID sql.NullInt32
	var vehicleID sql.NullInt32

	// Kendaraan yang dibooking (error → resource adalah ruangan, bukan kendaraan).
	bookedVehicleID, isVehicle := int32(0), false
	if vid, verr := s.q.GetVehicleIDByResourceID(ctx, req.ResourceID); verr == nil {
		bookedVehicleID, isVehicle = vid, true
	}

	// Cek jadwal maintenance kendaraan ini secara presisi tanggal - beda dari
	// pengecekan resource.Status di atas, yang cuma snapshot sesaat dan bisa
	// ketimpa balik ke AVAILABLE oleh transisi booking lain yang tak
	// berhubungan (mis. Complete() booking lain). Ini menangkap kasus jadwal
	// booking yang diminta memang bentrok dengan rentang tanggal maintenance,
	// terlepas dari status resource saat ini.
	if isVehicle {
		mc, merr := s.q.CheckMaintenanceConflict(ctx, repository.CheckMaintenanceConflictParams{
			VehicleID: bookedVehicleID, CheckStart: req.StartDate, CheckEnd: req.EndDate,
		})
		if merr != nil {
			return nil, merr
		}
		if mc > 0 {
			return nil, util.NewError(409, "kendaraan ini sedang/akan menjalani maintenance pada tanggal tersebut", util.ErrConflict)
		}
	}

	// Kendaraan yang punya supir tetap (vehicles.fixedDriverId) selalu pakai
	// supir itu - tidak ada pilihan lain, mengalahkan req.DriverID kalau FE
	// tetap mengirimnya. Beda dari GetFreeDriver di bawah (fallback lunak,
	// "supir kosong mana saja"), ini pasangan permanen yang eksplisit,
	// jadi ikut dicek SPD-nya juga (lihat explicitDriverPick di bawah).
	var fixedDriverID int32
	if isVehicle {
		if v, verr := s.q.GetVehicleByID(ctx, bookedVehicleID); verr == nil && v.FixedDriverId.Valid {
			fixedDriverID = v.FixedDriverId.Int32
		}
	}

	explicitDriverPick := false
	switch {
	case fixedDriverID != 0:
		// Kendaraannya = kendaraan yang dipesan (miliknya). Dulu diambil dari
		// booking aktif supir, jadi saat supir tetap sedang meminjam mobil
		// lain, booking baru untuk mobilnya ikut tertulis mobil pinjaman itu.
		driverID = sql.NullInt32{Int32: fixedDriverID, Valid: true}
		explicitDriverPick = true
		vehicleID = sql.NullInt32{Int32: bookedVehicleID, Valid: true}
	case req.DriverID != nil:
		// Supir pilihan pemohon wajib divalidasi di sini: daftar pilihan di FE
		// sudah menyaring supir non-aktif, tapi driverId datang dari request
		// jadi tanpa cek ini booking masih bisa dibuat untuk supir yang
		// sudah dinonaktifkan (baik dari menu Driver maupun menu Pengguna).
		drv, dErr := s.q.GetDriverByID(ctx, *req.DriverID)
		if dErr != nil || !drv.IsActive || !drv.UserIsActive {
			return nil, util.NewError(400, "supir yang dipilih tidak aktif", util.ErrBadRequest)
		}
		driverID = sql.NullInt32{Int32: *req.DriverID, Valid: true}
		explicitDriverPick = true
		// Supir yang sudah "memegang" kendaraan (punya booking aktif) → pakai
		// kendaraannya (jalur merge). Supir kosong → nanti pakai kendaraan yang dibooking.
		if vid, err := s.q.GetDriverActiveVehicleID(ctx, *req.DriverID); err == nil {
			vehicleID = sql.NullInt32{Int32: vid, Valid: true}
		}
	case isVehicle:
		// Booking kendaraan tanpa memilih supir & tanpa supir tetap → tempel
		// supir "kosong" yang senggang. Bila tak ada → booking tetap PENDING
		// tanpa supir (admin bisa menolak).
		if free, ferr := s.q.GetFreeDriver(ctx); ferr == nil {
			driverID = sql.NullInt32{Int32: free, Valid: true}
		}
	}

	// Booking kendaraan: bila kendaraan belum ditentukan (supir kosong / tanpa supir),
	// default ke kendaraan yang dibooking, supaya supir "memegangnya" saat disetujui.
	if !vehicleID.Valid && isVehicle {
		vehicleID = sql.NullInt32{Int32: bookedVehicleID, Valid: true}
	}

	// NOTE: PENDING booking conflict is no longer strictly blocking other PENDING bookings here,
	// but we might want to still check for APPROVED/ONGOING conflicts.
	// Actually, the new CheckBookingConflict already ignores PENDING if we want. Wait, CheckBookingConflict still checks PENDING. 
	// We'll leave it as is if they use the same resourceId, or maybe we remove the PENDING check in CheckBookingConflict? 
	// The plan says: "Jika status booking masih PENDING, jadwal supir dan kendaraan tersebut TETAP TERBUKA."
	// We should just not block it here. But CheckBookingConflict is resource-based (room/vehicle). We can just let it be for now since it's for resourceId (like room).

	bookingType := repository.BookingTypeNONSPD
	if req.BookingType == string(repository.BookingTypeSPD) {
		bookingType = repository.BookingTypeSPD
	}

	// Blokir keras kalau kendaraan/supir ini sedang dipakai SPD (atau
	// booking BARU ini sendiri SPD dan harinya sudah terisi apa pun) - lihat
	// vehicleSpdConflict/driverSpdConflict. Beda dari overlap biasa, ini
	// tidak ada opsi merge, ditolak langsung sebelum sempat masuk PENDING.
	// Supir yang di-auto-pick (bukan pilihan eksplisit) sengaja tidak
	// dicek di sini - kalau ternyata bentrok, tertangkap lagi (hard) saat
	// admin approve, tanpa memblokir keseluruhan booking gara-gara fallback.
	if isVehicle && vehicleID.Valid {
		conflict, cerr := s.vehicleSpdConflict(ctx, vehicleID.Int32, bookingType, req.StartDate, req.EndDate, 0)
		if cerr != nil {
			return nil, cerr
		}
		if conflict {
			return nil, util.NewError(409, "kendaraan ini sedang bertugas SPD pada tanggal tersebut", util.ErrConflict)
		}
	}
	if explicitDriverPick && driverID.Valid {
		conflict, cerr := s.driverSpdConflict(ctx, driverID.Int32, bookingType, req.StartDate, req.EndDate, 0)
		if cerr != nil {
			return nil, cerr
		}
		if conflict {
			return nil, util.NewError(409, "supir ini sedang bertugas SPD pada tanggal tersebut", util.ErrConflict)
		}
	}

	// Karyawan yang ikut (kendaraan saja); jumlah penumpang minimal
	// 1 (pemesan) + karyawan yang ikut.
	var passengerIDs []int32
	var guests []repository.BookingGuest
	if isVehicle {
		// Jumlah penumpang SELALU dihitung dari daftar: pemesan + karyawan
		// yang ikut + tamu (supir tidak dihitung). Angka passengerCount dari
		// klien diabaikan; kapasitas kendaraan dicek checkSeats.
		capacity, _ := s.vehicleCapacity(ctx, req.ResourceID)
		ids, perr := normalizePassengerIDs(ctx, s.q, int32(userID), req.PassengerIDs, capacity)
		if perr != nil {
			return nil, perr
		}
		if guests, perr = normalizeGuests(req.Guests); perr != nil {
			return nil, perr
		}
		if perr := checkSeats(len(ids), len(guests), capacity); perr != nil {
			return nil, perr
		}
		passengerIDs = ids
		req.PassengerCount = passengerTotal(len(ids), len(guests))
	}

	b, err := s.insertBookingOnce(ctx, repository.CreateBookingParams{
		UserId:            int32(userID),
		ResourceId:        req.ResourceID,
		StartDate:         req.StartDate,
		EndDate:           req.EndDate,
		Purpose:           req.Purpose,
		PassengerCount:    req.PassengerCount,
		AssignedDriverId:  driverID,
		AssignedVehicleId: vehicleID,
		BookingType:       bookingType,
	}, bookingLocations(isVehicle, req.PickupLocation, req.Destination))
	if err != nil {
		return nil, err
	}

	logAudit(ctx, s.q, actor, "CREATE", "Booking", b.ID, "Booking dibuat")

	var addedPassengers []int32
	if len(passengerIDs) > 0 {
		addedPassengers, _ = s.q.ReplaceBookingPassengers(ctx, b.ID, passengerIDs, int32(userID))
	}
	if len(guests) > 0 {
		_ = s.q.ReplaceBookingGuests(ctx, b.ID, guests, int32(userID))
	}

	full, _ := s.q.GetBookingByID(ctx, b.ID)
	s.notifyPassengersAdded(ctx, full, addedPassengers)

	// Notifikasi: booking baru butuh persetujuan → semua admin; supir yang
	// sudah dipilih/otomatis ditugaskan ikut tahu ada booking masuk.
	if s.notif != nil {
		s.notif.NotifyAdmins("BOOKING_CREATED", "Booking baru",
			"Ada booking baru yang menunggu persetujuan: "+bookingLabel(full), map[string]any{"bookingId": b.ID})
		s.notifyDriver(ctx, driverID, "NEW_BOOKING", "Booking masuk",
			driverTripLabel(full)+" — Anda ditugaskan, menunggu persetujuan admin", b.ID)
		s.notifyRoomBookingKeepers(ctx, full, "NEW_BOOKING", "Booking ruangan masuk",
			"menunggu persetujuan admin", 0)
	}

	return serializeBookingByID(full), nil
}

func (s *BookingService) Cancel(ctx context.Context, id int32, req CancelBookingRequest, actor AuditActor, role string) (map[string]any, error) {
	userID := int(actor.UserID)
	note := strings.TrimSpace(req.Note)
	b, err := s.q.GetBookingByID(ctx, id)
	if err != nil {
		return nil, util.ErrNotFound
	}
	// Hanya pemilik booking atau admin. Dulu cek pemilik hanya untuk
	// EMPLOYEE, sehingga DRIVER/ROOM_KEEPER bisa membatalkan booking orang lain.
	if role != "ADMIN" && int(b.UserId) != userID {
		return nil, util.ErrForbidden
	}
	// PENDING: pemilik atau admin. APPROVED yang belum dimulai: hanya admin
	// (keputusan bisnis CN-03/04) - karyawan menghubungi admin.
	switch b.Status {
	case repository.BookingStatusPENDING:
	case repository.BookingStatusAPPROVED:
		if role != "ADMIN" {
			return nil, util.NewError(403,
				"booking yang sudah disetujui hanya bisa dibatalkan admin - hubungi admin", util.ErrForbidden)
		}
	default:
		return nil, util.NewError(400,
			"hanya booking yang menunggu persetujuan atau disetujui (belum dimulai) yang bisa dibatalkan", util.ErrBadRequest)
	}
	// UPDATE bersyarat status: tidak menimpa booking yang baru saja dimulai.
	if _, err = s.q.CancelBooking(ctx, id); errors.Is(err, sql.ErrNoRows) {
		return nil, util.NewError(409, "status booking baru saja berubah - muat ulang lalu coba lagi", util.ErrConflict)
	} else if err != nil {
		return nil, err
	}
	// Supir booking yang dibatalkan dilepas bila tidak punya booking aktif lain.
	syncDriverHolds(ctx, s.q, b.AssignedDriverId)

	byAdmin := role == "ADMIN" && int(b.UserId) != userID
	cancelDesc := "Booking dibatalkan oleh pemohon"
	if byAdmin {
		cancelDesc = "Booking dibatalkan oleh admin"
	}
	// Pembatalan sebelumnya sama sekali tidak tercatat di audit_logs, padahal
	// frontend sudah punya entri "Dibatalkan" di timeline - akibatnya booking
	// yang dibatalkan kelihatan berhenti mendadak tanpa jejak pelakunya.
	// Alasan ikut di deskripsi: timeline booking membaca audit_logs.
	auditNote, reason := ": tanpa alasan", ""
	if note != "" {
		auditNote, reason = ": "+note, " Alasan: "+note
	}
	logAudit(ctx, s.q, actor, "CANCEL", "Booking", id, cancelDesc+auditNote)
	// Notifikasi: pembatalan → admin, pemohon (bila dibatalkan admin), dan
	// supir yang ditugaskan (bila ada).
	if s.notif != nil {
		s.notif.NotifyAdmins("BOOKING_CANCELLED", "Booking dibatalkan",
			cancelDesc+"."+reason, map[string]any{"bookingId": id, "note": note})
		if byAdmin {
			s.notif.Notify(b.UserId, "BOOKING_CANCELLED", "Booking dibatalkan",
				"Booking Anda dibatalkan oleh admin."+reason, map[string]any{"bookingId": id, "note": note})
		}
		s.notifyDriver(ctx, b.AssignedDriverId, "BOOKING_CANCELLED", "Booking dibatalkan",
			bookingLabel(b)+" — dibatalkan, Anda tidak jadi bertugas."+reason, id)
		s.notifyRoomBookingKeepers(ctx, b, "BOOKING_CANCELLED", "Booking ruangan dibatalkan",
			strings.ToLower(cancelDesc[:1])+cancelDesc[1:]+"."+reason, 0)
		s.notifyPassengers(ctx, id, "BOOKING_CANCELLED", "Perjalanan dibatalkan",
			"Perjalanan yang Anda ikuti dibatalkan: "+bookingLabel(b)+"."+reason)
	}
	full, _ := s.q.GetBookingByID(ctx, id)
	return serializeBookingByID(full), nil
}

type ApproveBookingResponse struct {
	Data    map[string]any `json:"data"`
	Warning string         `json:"warning,omitempty"`
}

// hasUnresolvedVehicleConflict reports whether b's assigned vehicle already
// has another APPROVED/ONGOING booking overlapping b's time window. Bookings
// already linked to b via merge are discounted - they're meant to share the
// vehicle (same pattern as MergeBookings' own conflict check).
func (s *BookingService) hasUnresolvedVehicleConflict(ctx context.Context, b repository.GetBookingByIDRow) (bool, error) {
	if !b.AssignedVehicleId.Valid {
		return false, nil
	}
	count, err := s.q.CheckVehicleConflict(ctx, repository.CheckVehicleConflictParams{
		AssignedVehicleId: b.AssignedVehicleId,
		CheckStart:        b.StartDate,
		CheckEnd:          b.EndDate,
		ExcludeID:         b.ID,
	})
	if err != nil {
		return false, err
	}
	if count == 0 {
		return false, nil
	}
	merges, _ := s.q.GetBookingMerges(ctx, b.ID)
	for _, m := range merges {
		other, err := s.q.GetBookingByID(ctx, m.OtherBookingID)
		if err != nil {
			continue
		}
		if other.AssignedVehicleId.Valid && other.AssignedVehicleId.Int32 == b.AssignedVehicleId.Int32 &&
			other.StartDate.Before(b.EndDate) && other.EndDate.After(b.StartDate) {
			count--
		}
	}
	return count > 0, nil
}

// effectiveConflictWindow expands [start,end) to full calendar day
// boundaries when the booking is SPD. SPD represents genuine physical
// unavailability (dinas jauh) - the vehicle/driver can't be anywhere else
// for the WHOLE day(s) the trip touches, not just its literal hours.
// NON_SPD bookings are returned unchanged (existing hour-precise, mergeable
// overlap logic is untouched by this rule).
func effectiveConflictWindow(bookingType repository.BookingType, start, end time.Time) (time.Time, time.Time) {
	if bookingType != repository.BookingTypeSPD {
		return start, end
	}
	// Hari kalender WIB, bukan zona nilai yang masuk. Dulu dipotong di
	// start.Location(): klien yang mengirim UTC ("Z", mis. mobile) mendapat
	// "hari" 07:00–07:00 WIB, sedangkan klien yang mengirim +07:00 (web)
	// mendapat 00:00–24:00 — aturan yang sama berperilaku beda per klien.
	dayStart := util.StartOfDayWIB(start)
	dayEnd := util.StartOfDayWIB(end).AddDate(0, 0, 1)
	return dayStart, dayEnd
}

// vehicleSpdConflict / driverSpdConflict report whether assigning this
// vehicle/driver for [start,end) as bookingType would violate SPD day-
// exclusivity against another APPROVED/ONGOING booking - see
// CheckVehicleSpdConflict's SQL comment for the exact rule. Unlike
// hasUnresolvedVehicleConflict, there is no merge escape hatch here: SPD
// conflicts are real-world unavailability, not a scheduling preference.
func (s *BookingService) vehicleSpdConflict(ctx context.Context, vehicleID int32, bookingType repository.BookingType, start, end time.Time, excludeID int32) (bool, error) {
	cs, ce := effectiveConflictWindow(bookingType, start, end)
	count, err := s.q.CheckVehicleSpdConflict(ctx, repository.CheckVehicleSpdConflictParams{
		VehicleID:  vehicleID,
		ExcludeID:  excludeID,
		NewIsSpd:   bookingType == repository.BookingTypeSPD,
		CheckStart: cs,
		CheckEnd:   ce,
	})
	return count > 0, err
}

func (s *BookingService) driverSpdConflict(ctx context.Context, driverID int32, bookingType repository.BookingType, start, end time.Time, excludeID int32) (bool, error) {
	cs, ce := effectiveConflictWindow(bookingType, start, end)
	count, err := s.q.CheckDriverSpdConflict(ctx, repository.CheckDriverSpdConflictParams{
		DriverID:   driverID,
		ExcludeID:  excludeID,
		NewIsSpd:   bookingType == repository.BookingTypeSPD,
		CheckStart: cs,
		CheckEnd:   ce,
	})
	return count > 0, err
}

func (s *BookingService) Approve(ctx context.Context, id int32, req ApproveBookingRequest, actor AuditActor) (ApproveBookingResponse, error) {
	approverID := int(actor.UserID)
	b, err := s.q.GetBookingByID(ctx, id)
	if err != nil {
		return ApproveBookingResponse{}, util.ErrNotFound
	}
	// Sama dengan Reject: admin tidak boleh memutuskan booking miliknya
	// sendiri (B21) - butuh admin lain.
	if int(b.UserId) == approverID {
		return ApproveBookingResponse{}, util.ErrSelfApproval
	}
	if b.Status != repository.BookingStatusPENDING {
		return ApproveBookingResponse{}, util.ErrBookingNotPending
	}
	// Alihkan & Setujui: yang diperiksa pasangan pengganti, bukan resource
	// lama (yang mungkin justru bentrok/nonaktif - alasan dialihkan).
	if req.wantsReassign() {
		return s.approveWithReassign(ctx, b, req, actor)
	}
	if err := s.checkResourceBookable(ctx, b.ResourceId); err != nil {
		return ApproveBookingResponse{}, err
	}
	// Ruangan tidak bisa dipakai dua rapat sekaligus (B8). Booking PENDING
	// yang bentrok boleh ada; yang disetujui lebih dulu menang.
	if b.ResourceType == repository.ResourceTypeROOM {
		if err := requireRoomHasKeeper(ctx, s.q, b.ResourceId); err != nil {
			return ApproveBookingResponse{}, err
		}
		if n, rerr := s.q.CountActiveResourceOverlap(ctx, b.ResourceId, b.StartDate, b.EndDate, b.ID); rerr != nil {
			return ApproveBookingResponse{}, rerr
		} else if n > 0 {
			return ApproveBookingResponse{}, util.NewError(409,
				"ruangan ini sudah dipakai booking lain yang disetujui pada jam tersebut - alihkan ke ruangan lain atau tolak booking ini",
				util.ErrConflict)
		}
	}

	// Menyetujui tidak boleh menabrak kendaraan/supir yang sudah dipakai booking
	// lain yang bentrok jadwalnya - admin harus gabungkan (merge) atau alihkan
	// resource-nya dulu. Booking yang sudah ter-merge dikecualikan (lihat helper).
	conflict, err := s.hasUnresolvedVehicleConflict(ctx, b)
	if err != nil {
		return ApproveBookingResponse{}, err
	}
	if conflict {
		return ApproveBookingResponse{}, util.NewError(409,
			"kendaraan ini sudah dipakai booking lain yang bentrok jadwalnya - gabungkan (merge) atau alihkan ke kendaraan lain sebelum menyetujui",
			util.ErrConflict)
	}
	if b.AssignedDriverId.Valid && b.AssignedVehicleId.Valid {
		if holder, herr := s.q.GetVehicleCurrentAssignment(ctx, b.AssignedVehicleId.Int32); herr == nil && holder.DriverId != b.AssignedDriverId.Int32 {
			return ApproveBookingResponse{}, util.NewError(409,
				"kendaraan ini sedang dipegang supir lain - gabungkan (merge) atau alihkan ke kendaraan lain sebelum menyetujui",
				util.ErrConflict)
		}
	}
	// Satu supir tidak boleh disetujui untuk dua perjalanan yang jamnya
	// bertumpuk (supir otomatis saat Create bisa saja sudah dipakai booking
	// lain yang disetujui lebih dulu).
	if b.AssignedDriverId.Valid {
		// Supir yang dinonaktifkan setelah booking dibuat (DU-03).
		if drv, derr := s.q.GetDriverByID(ctx, b.AssignedDriverId.Int32); derr == nil && (!drv.IsActive || !drv.UserIsActive) {
			return ApproveBookingResponse{}, util.NewError(409,
				"supir booking ini sudah nonaktif - alihkan ke supir lain sebelum menyetujui", util.ErrConflict)
		}
		if dc, derr := s.hasDriverConflict(ctx, b.AssignedDriverId.Int32, b); derr == nil && dc {
			return ApproveBookingResponse{}, util.NewError(409,
				"supir ini sudah ditugaskan di booking lain yang bentrok jadwalnya - pilih supir lain atau gabungkan (merge) sebelum menyetujui",
				util.ErrConflict)
		}
	}

	// SPD day-exclusivity - hard block, tanpa opsi merge (beda dari
	// pengecekan di atas). Jaring pengaman kedua: Create()/AssignVehicle()
	// sudah menolak ini lebih awal untuk jalur normal, tapi supir yang
	// di-auto-pick saat Create() sengaja tidak dicek di sana (lihat
	// komentar di Create()), jadi bisa saja baru ketahuan di sini.
	if b.AssignedVehicleId.Valid {
		if vc, cerr := s.vehicleSpdConflict(ctx, b.AssignedVehicleId.Int32, b.BookingType, b.StartDate, b.EndDate, b.ID); cerr == nil && vc {
			return ApproveBookingResponse{}, util.NewError(409,
				"kendaraan ini sedang bertugas SPD pada tanggal tersebut", util.ErrConflict)
		}
	}
	if b.AssignedDriverId.Valid {
		if dc, cerr := s.driverSpdConflict(ctx, b.AssignedDriverId.Int32, b.BookingType, b.StartDate, b.EndDate, b.ID); cerr == nil && dc {
			return ApproveBookingResponse{}, util.NewError(409,
				"supir ini sedang bertugas SPD pada tanggal tersebut", util.ErrConflict)
		}
	}

	// Jadwal maintenance - jaring pengaman kedua: bisa saja maintenance baru
	// dijadwalkan SETELAH booking ini masuk PENDING (Create() hanya cek
	// kondisi saat itu), jadi dicek ulang di sini sebelum benar-benar disetujui.
	if b.AssignedVehicleId.Valid {
		if mc, merr := s.q.CheckMaintenanceConflict(ctx, repository.CheckMaintenanceConflictParams{
			VehicleID: b.AssignedVehicleId.Int32, CheckStart: b.StartDate, CheckEnd: b.EndDate,
		}); merr == nil && mc > 0 {
			return ApproveBookingResponse{}, util.NewError(409,
				"kendaraan ini sedang/akan menjalani maintenance pada tanggal tersebut", util.ErrConflict)
		}
	}

	warningMsg := ""

	// Check if this booking has a vehicle assigned
	if b.AssignedVehicleId.Valid {
		v, err := s.q.GetVehicleByID(ctx, b.AssignedVehicleId.Int32)
		if err == nil {
			overlapCount, _ := s.q.GetOverlappingPassengerCount(ctx, repository.GetOverlappingPassengerCountParams{
				AssignedVehicleId: b.AssignedVehicleId,
				CheckStart:         b.StartDate,
				CheckEnd:           b.EndDate,
				ExcludeID:               b.ID,
			})
			if int(overlapCount) + int(b.PassengerCount) > int(v.Capacity) {
				warningMsg = "Warning: Vehicle capacity overload! (Remaining capacity is negative). Please substitute vehicle if needed."
			}
		}
	}

	// UPDATE bersyarat status PENDING: dua admin yang menyetujui bersamaan
	// tidak bisa sama-sama berhasil (AP-12).
	_, err = s.q.ApproveBooking(ctx, repository.ApproveBookingParams{
		ID:           id,
		ApprovedById: sql.NullInt32{Int32: int32(approverID), Valid: true},
	})
	if errors.Is(err, sql.ErrNoRows) {
		return ApproveBookingResponse{}, util.ErrBookingNotPending
	}
	if err != nil {
		return ApproveBookingResponse{}, err
	}

	// Kepemilikan kendaraan mengikuti booking aktif supir (lihat syncDriverHold).
	syncDriverHolds(ctx, s.q, b.AssignedDriverId)

	_, _ = s.q.CreateApprovalLog(ctx, repository.CreateApprovalLogParams{
		BookingId:  id,
		ApproverId: int32(approverID),
		// Nilai enum approval_action adalah APPROVED; dulu "APPROVE" sehingga
		// insert selalu ditolak & riwayat persetujuan kosong (B13).
		Action: repository.ApprovalActionAPPROVED,
		Note:       sql.NullString{String: req.Note, Valid: req.Note != ""},
	})
	// Persetujuan dulu HANYA masuk approval_logs, bukan audit_logs - padahal
	// timeline aktivitas booking dibaca dari audit_logs (lihat
	// GetBookingActivity). Efeknya langkah terpenting di alur booking justru
	// tidak pernah muncul di riwayat. Reject sudah menulis keduanya; Approve
	// sekarang disamakan.
	approveDesc := "Booking disetujui"
	if req.Note != "" {
		approveDesc += ": " + req.Note
	}
	logAudit(ctx, s.q, actor, "APPROVE", "Booking", id, approveDesc)

	full, _ := s.q.GetBookingByID(ctx, id)

	// Notifikasi persetujuan.
	if s.notif != nil {
		// Pemohon (karyawan).
		s.notif.Notify(full.UserId, "BOOKING_APPROVED", "Booking disetujui",
			"Booking Anda telah disetujui", map[string]any{"bookingId": full.ID})
		// Supir yang ditugaskan → booking resmi jadi tugasnya.
		s.notifyDriver(ctx, full.AssignedDriverId, "NEW_BOOKING", "Booking disetujui",
			driverTripLabel(full)+" — disetujui, Anda bertugas", full.ID)
		// Karyawan yang ikut.
		s.notifyPassengers(ctx, full.ID, "BOOKING_APPROVED", "Perjalanan disetujui",
			"Perjalanan yang Anda ikuti disetujui: "+bookingLabel(full)+".")
		// Booking ruangan → semua penjaga ruangan itu.
		s.notifyRoomBookingKeepers(ctx, full, "ROOM_BOOKED", "Ruangan dipesan", "disetujui", 0)
	}

	return ApproveBookingResponse{
		Data:    serializeBookingByID(full),
		Warning: warningMsg,
	}, nil
}

func (s *BookingService) Reject(ctx context.Context, id int32, req RejectBookingRequest, actor AuditActor) (map[string]any, error) {
	approverID := int(actor.UserID)
	b, err := s.q.GetBookingByID(ctx, id)
	if err != nil {
		return nil, util.ErrNotFound
	}
	if int(b.UserId) == approverID {
		return nil, util.ErrSelfApproval
	}
	if b.Status != repository.BookingStatusPENDING {
		return nil, util.ErrBookingNotPending
	}

	if _, err = s.q.RejectBooking(ctx, repository.RejectBookingParams{
		ID: id, ApprovedById: sql.NullInt32{Int32: int32(approverID), Valid: true},
	}); errors.Is(err, sql.ErrNoRows) {
		return nil, util.ErrBookingNotPending
	} else if err != nil {
		return nil, err
	}

	_, _ = s.q.CreateApprovalLog(ctx, repository.CreateApprovalLogParams{
		BookingId:  id,
		ApproverId: int32(approverID),
		Action:     repository.ApprovalActionREJECTED,
		Note:       sql.NullString{String: req.Note, Valid: true},
	})
	logAudit(ctx, s.q, actor, "REJECT", "Booking", id, "Booking ditolak: "+req.Note)

	full, _ := s.q.GetBookingByID(ctx, id)
	if s.notif != nil {
		s.notif.Notify(b.UserId, "BOOKING_REJECTED", "Booking ditolak",
			"Booking Anda ditolak", map[string]any{"bookingId": id, "note": req.Note})
		s.notifyDriver(ctx, b.AssignedDriverId, "BOOKING_REJECTED", "Booking ditolak",
			bookingLabel(b)+" — ditolak admin, Anda tidak jadi bertugas", id)
		s.notifyRoomBookingKeepers(ctx, b, "BOOKING_REJECTED", "Booking ruangan ditolak", "ditolak admin", 0)
		s.notifyPassengers(ctx, id, "BOOKING_REJECTED", "Perjalanan ditolak",
			"Perjalanan yang Anda ikuti ditolak admin: "+bookingLabel(b)+".")
	}
	go util.SendBookingStatusEmail(b.UserName, b.UserName, int(id), b.ResourceName, "REJECTED", req.Note)
	return serializeBookingByID(full), nil
}

func (s *BookingService) AssignVehicle(ctx context.Context, id int32, req AssignVehicleRequest, actor AuditActor) (map[string]any, error) {
	b, err := s.q.GetBookingByID(ctx, id)
	if err != nil {
		return nil, util.ErrNotFound
	}
	// Tugaskan / GANTI supir & kendaraan hanya selama booking disetujui dan
	// belum dimulai. Setelah berjalan (ONGOING dst.) tidak bisa diganti.
	if b.Status != repository.BookingStatusAPPROVED {
		return nil, util.NewError(409,
			"supir & kendaraan hanya bisa ditugaskan / diganti saat booking disetujui dan belum dimulai", util.ErrForbidden)
	}
	if b.ResourceType != repository.ResourceTypeVEHICLE {
		return nil, util.NewError(400, "assignment only applies to vehicle bookings", util.ErrBadRequest)
	}
	replacing := b.AssignedDriverId.Valid
	if replacing {
		// Booking gabungan berbagi supir & kendaraan - mengganti satu booking
		// saja membuat grupnya tidak sinkron.
		if merges, _ := s.q.GetBookingMerges(ctx, id); len(merges) > 0 {
			return nil, util.NewError(409,
				"booking ini digabung dengan booking lain - supir & kendaraannya tidak bisa diganti sendiri", util.ErrConflict)
		}
		if b.AssignedDriverId.Int32 == req.DriverID && b.AssignedVehicleId.Valid && b.AssignedVehicleId.Int32 == req.VehicleID {
			return nil, util.NewError(400, "supir dan kendaraan sama dengan yang sekarang", util.ErrBadRequest)
		}
	}

	driver, vehicle, err := s.validateAssignment(ctx, b, req.DriverID, req.VehicleID)
	if err != nil {
		return nil, err
	}

	// Pemegang kendaraan baru SEBELUM penugasan - untuk notifikasi bila
	// kendaraan tanpa supir tetap (setelah sinkron pegangan sudah berpindah).
	newVehicleHolder := s.vehicleHolder(ctx, req.VehicleID)

	if err = s.q.AssignVehicleAndUpdateResource(ctx, id, req.DriverID, req.VehicleID, vehicle.ResourceId); err != nil {
		return nil, err
	}
	// Supir lama melepas / pindah ke booking aktif berikutnya; supir baru
	// memegang kendaraan ini (B5 — dulu catatan penugasan tidak ikut berubah).
	syncDriverHolds(ctx, s.q, b.AssignedDriverId, sql.NullInt32{Int32: req.DriverID, Valid: true})

	isReassigned := vehicle.ResourceId != b.ResourceId
	desc := "Supir dan kendaraan ditugaskan ke booking"
	if isReassigned {
		desc = "Kendaraan dialihkan: resource diperbarui dari permintaan awal"
	}
	if replacing {
		// Ganti setelah disetujui: catat apa yang berubah (lama → baru).
		var changes []string
		if b.AssignedDriverId.Int32 != driver.ID {
			changes = append(changes, "supir "+b.DriverName.String+" → "+driver.UserName)
		}
		if !b.AssignedVehicleId.Valid || b.AssignedVehicleId.Int32 != vehicle.ID {
			changes = append(changes, "kendaraan "+vehicleLabel(b.ResourceName, b.PlateNumber.String)+
				" → "+vehicleLabel(vehicle.ResourceName, vehicle.PlateNumber))
		}
		desc = "Diganti oleh admin: " + strings.Join(changes, "; ")
	}
	logAudit(ctx, s.q, actor, "ASSIGN", "Booking", id, desc)

	full, _ := s.q.GetBookingByID(ctx, id)

	// Pemohon, supir baru, supir yang diganti, dan pemilik mobil masing-masing
	// mendapat pesan sesuai posisinya - lihat booking_assign_notify.go.
	s.notifyAssignment(ctx, b, full, driver, vehicle.ID, newVehicleHolder, false)
	if b.AssignedDriverId.Int32 != driver.ID || b.AssignedVehicleId.Int32 != vehicle.ID {
		title := "Supir & kendaraan ditugaskan"
		if b.AssignedDriverId.Valid {
			title = "Supir / kendaraan dialihkan"
		}
		s.notifyPassengers(ctx, id, notifBookingReassigned, title,
			"Perjalanan "+formatWIB(full.StartDate)+": "+vehicleLabel(vehicle.ResourceName, vehicle.PlateNumber)+
				" dengan supir "+driver.UserName+".")
	}

	return serializeBookingByID(full), nil
}

func (s *BookingService) Start(ctx context.Context, id int32, odometer *int32, location, photoURL string, actor AuditActor, role string) (map[string]any, error) {
	userID := int(actor.UserID)
	b, err := s.q.GetBookingByID(ctx, id)
	if err != nil {
		return nil, util.ErrNotFound
	}
	if b.Status != repository.BookingStatusAPPROVED {
		return nil, util.NewError(409, "only APPROVED bookings can be started", util.ErrForbidden)
	}

	switch role {
	case "DRIVER":
		if b.ResourceType != repository.ResourceTypeVEHICLE {
			return nil, util.NewError(400, "driver can only start vehicle bookings", util.ErrBadRequest)
		}
		d, err := s.q.GetDriverByUserID(ctx, int32(userID))
		if err != nil || !b.AssignedDriverId.Valid || b.AssignedDriverId.Int32 != d.ID {
			return nil, util.ErrForbidden  
		}
	case "ROOM_KEEPER":
		if b.ResourceType != repository.ResourceTypeROOM {
			return nil, util.NewError(400, "room keeper can only start room bookings", util.ErrBadRequest)
		}
		if err := s.requireRoomKeeperOf(ctx, int32(userID), b.ResourceId); err != nil {
			return nil, err
		}
	case "EMPLOYEE":
		// Booking owner can self-serve room bookings (no room keeper needed on-site).
		if b.ResourceType != repository.ResourceTypeROOM {
			return nil, util.NewError(400, "employee can only start room bookings", util.ErrBadRequest)
		}
		if int(b.UserId) != userID {
			return nil, util.ErrForbidden
		}
	case "ADMIN":
		// admin can start any type
	default:
		return nil, util.ErrForbidden
	}

	// Booking kendaraan wajib punya supir sebelum dimulai (ST-07) - UI sudah
	// menyembunyikan tombolnya, API kini ikut menolak.
	if b.ResourceType == repository.ResourceTypeVEHICLE && !b.AssignedDriverId.Valid {
		return nil, util.NewError(400, "booking kendaraan belum punya supir - tugaskan supir dulu", util.ErrBadRequest)
	}

	// Jadwal maintenance - jaring pengaman ketiga (setelah Create/Approve):
	// bisa saja maintenance baru dijadwalkan SETELAH booking ini disetujui,
	// jadi dicek ulang sebelum benar-benar dijalankan (dikerjakan/berlangsung).
	if b.ResourceType == repository.ResourceTypeVEHICLE && b.AssignedVehicleId.Valid {
		if mc, merr := s.q.CheckMaintenanceConflict(ctx, repository.CheckMaintenanceConflictParams{
			VehicleID: b.AssignedVehicleId.Int32, CheckStart: b.StartDate, CheckEnd: b.EndDate,
		}); merr == nil && mc > 0 {
			return nil, util.NewError(409,
				"kendaraan ini sedang/akan menjalani maintenance pada tanggal tersebut", util.ErrConflict)
		}
	}

	now := time.Now().UTC()
	// Boleh dimulai lebih awal sesuai Pengaturan (SPD / Non-SPD / ruangan).
	if from := s.startableFrom(ctx, b); now.Before(from) {
		return nil, util.NewError(400,
			"booking ini baru bisa dimulai mulai "+formatWIB(from)+
				" ("+itoa(int32(b.StartDate.Sub(from).Minutes()))+" menit sebelum jadwal)",
			util.ErrBadRequest)
	}
	if now.After(b.EndDate) {
		return nil, util.NewError(400, "booking period has already ended", util.ErrBadRequest)
	}
	// Odometer awal trip harus data faktual kendaraan (sama seperti dicek di
	// FuelExpenseService.Create) - divalidasi SEBELUM StartBooking/UpdateResourceStatus
	// di bawah supaya kalau ditolak, tidak ada state booking yang sudah terlanjur berubah.
	if odometer != nil && b.ResourceType == repository.ResourceTypeVEHICLE && b.AssignedVehicleId.Valid {
		if veh, verr := s.q.GetVehicleByID(ctx, b.AssignedVehicleId.Int32); verr == nil && *odometer < veh.CurrentOdometer {
			return nil, util.NewError(400,
				"odometer tidak boleh kurang dari catatan kendaraan saat ini ("+itoa(veh.CurrentOdometer)+" km)",
				util.ErrBadRequest)
		}
	}

	if _, err = s.q.StartBooking(ctx, id); err != nil {
		return nil, err
	}
	// Resource dianggap sedang dipakai selama booking ONGOING — dikembalikan ke
	// AVAILABLE otomatis saat Complete(). Lihat resource_status enum (IN_USE).
	_, _ = s.q.UpdateResourceStatus(ctx, repository.UpdateResourceStatusParams{
		ID: b.ResourceId, Status: repository.ResourceStatusINUSE,
	})
	// Simpan odometer awal + lokasi + foto (khusus booking kendaraan).
	if b.ResourceType == repository.ResourceTypeVEHICLE && (odometer != nil || location != "" || photoURL != "") {
		var odo sql.NullInt32
		if odometer != nil {
			odo = sql.NullInt32{Int32: *odometer, Valid: true}
		}
		_ = s.q.SetBookingStartTrip(ctx, id, odo,
			sql.NullString{String: location, Valid: location != ""},
			sql.NullString{String: photoURL, Valid: photoURL != ""},
		)
	}
	startDesc := "Perjalanan dimulai"
	if odometer != nil {
		startDesc += " (odometer awal " + itoa(*odometer) + " km)"
	}
	logAudit(ctx, s.q, actor, "START", "Booking", id, startDesc)
	s.syncMergedBookingStatus(ctx, id, repository.BookingStatusONGOING, actor)
	// Trip yang berjalan menjadi kendaraan yang dipegang supir.
	syncDriverHolds(ctx, s.q, b.AssignedDriverId)

	full, _ := s.q.GetBookingByID(ctx, id)
	// Notifikasi: perjalanan dimulai → pemohon.
	if s.notif != nil {
		s.notif.Notify(full.UserId, "BOOKING_STARTED", "Perjalanan dimulai",
			"Perjalanan booking Anda telah dimulai", map[string]any{"bookingId": id})
		s.notifyRoomBookingKeepers(ctx, full, "BOOKING_STARTED", "Booking ruangan dimulai",
			"telah dimulai", actor.UserID)
	}
	return serializeBookingByID(full), nil
}

// syncMergedBookingStatus mirrors a status transition onto a booking's merge
// partner(s) - a merged pair rides one trip, so starting/completing either
// side means the other is happening too, not staying behind at its old
// status. Skips the acted-upon booking's own side effects (overtime, trip
// photos, notifications) to avoid double-counting; the partner just needs
// its status and resource to reflect reality.
func (s *BookingService) syncMergedBookingStatus(ctx context.Context, bookingID int32, newStatus repository.BookingStatus, actor AuditActor) {
	merges, err := s.q.GetBookingMerges(ctx, bookingID)
	if err != nil {
		return
	}
	for _, m := range merges {
		partnerID := m.OtherBookingID
		partner, err := s.q.GetBookingByID(ctx, partnerID)
		if err != nil {
			continue
		}
		switch newStatus {
		case repository.BookingStatusONGOING:
			if partner.Status != repository.BookingStatusAPPROVED {
				continue
			}
			if _, err := s.q.StartBooking(ctx, partnerID); err != nil {
				continue
			}
			_, _ = s.q.UpdateResourceStatus(ctx, repository.UpdateResourceStatusParams{
				ID: partner.ResourceId, Status: repository.ResourceStatusINUSE,
			})
		case repository.BookingStatusCOMPLETED:
			if partner.Status != repository.BookingStatusONGOING && partner.Status != repository.BookingStatusOVERDUE &&
				partner.Status != repository.BookingStatusRETURNED {
				continue
			}
			if _, err := s.q.CompleteBooking(ctx, partnerID); err != nil {
				continue
			}
			syncResourceStatus(ctx, s.q, partner.ResourceId, false)
		case repository.BookingStatusRETURNED:
			if ok, err := s.q.MarkBookingReturned(ctx, partnerID); err != nil || !ok {
				continue
			}
			syncResourceStatus(ctx, s.q, partner.ResourceId, false)
		default:
			continue
		}
		// Aksinya ditulis sebagai START/COMPLETE, BUKAN string status mentah
		// ("ONGOING"/"COMPLETED"). Frontend memetakan action → label/ikon
		// timeline lewat map dengan kunci tertutup, jadi status mentah tadi
		// tidak punya entri dan bikin detail booking gabungan error saat
		// dirender. Aktornya tetap orang yang memicu transisi di booking
		// utama - transisi ini konsekuensi aksinya, bukan aksi sistem.
		syncAction := "START"
		if newStatus == repository.BookingStatusCOMPLETED {
			syncAction = "COMPLETE"
		} else if newStatus == repository.BookingStatusRETURNED {
			syncAction = "SUBMIT_RETURN_REPORT"
		}
		logAudit(ctx, s.q, actor, syncAction, "Booking", partnerID,
			"Auto-sinkron dari booking gabungan #"+itoa(bookingID))
		if s.notif != nil {
			label := "Perjalanan dimulai"
			code := "BOOKING_STARTED"
			if newStatus == repository.BookingStatusCOMPLETED {
				label, code = "Booking selesai", "BOOKING_COMPLETED"
			} else if newStatus == repository.BookingStatusRETURNED {
				label, code = "Kendaraan sudah kembali", "RETURN_REPORT"
			}
			s.notif.Notify(partner.UserId, code, label,
				label+" (booking gabungan)", map[string]any{"bookingId": partnerID})
		}
	}
}

func (s *BookingService) Complete(ctx context.Context, id int32, actor AuditActor, role string) (map[string]any, error) {
	userID := int(actor.UserID)
	b, err := s.q.GetBookingByID(ctx, id)
	if err != nil {
		return nil, util.ErrNotFound
	}
	if b.Status != repository.BookingStatusONGOING && b.Status != repository.BookingStatusOVERDUE &&
		b.Status != repository.BookingStatusRETURNED {
		return nil, util.NewError(409, "booking must be ONGOING, OVERDUE, or RETURNED to complete", util.ErrForbidden)
	}
	switch role {
	case "ROOM_KEEPER":
		if b.ResourceType != repository.ResourceTypeROOM {
			return nil, util.NewError(400, "room keeper can only complete room bookings", util.ErrBadRequest)
		}
		if err := s.requireRoomKeeperOf(ctx, int32(userID), b.ResourceId); err != nil {
			return nil, err
		}
	case "EMPLOYEE":
		// Booking owner can self-serve room bookings (no room keeper needed on-site).
		if b.ResourceType != repository.ResourceTypeROOM {
			return nil, util.NewError(400, "employee can only complete room bookings", util.ErrBadRequest)
		}
		if int(b.UserId) != userID {
			return nil, util.ErrForbidden
		}
	case "ADMIN":
		// admin can complete any type
	default:
		return nil, util.ErrForbidden
	}

	if _, err = s.q.CompleteBooking(ctx, id); err != nil {
		return nil, err
	}
	// Status resource dihitung ulang: AVAILABLE, atau tetap MAINTENANCE bila
	// maintenance diajukan selama trip berlangsung (B10).
	syncResourceStatus(ctx, s.q, b.ResourceId, false)

	// Overtime: jam akhir kerja mengikuti jadwal booking (endDate). Kendaraan
	// yang baru kembali setelah endDate dicatat sebagai overtime supir bila
	// kelebihannya melebihi ambang di pengaturan (default 0 jam), mis. jadwal
	// berakhir 16:30, kembali 18:00 -> overtime 1 jam 30 menit. SPD hanya
	// dihitung bila diaktifkan di pengaturan (lihat booking_overtime.go).
	var overtimeMins int32
	if apply, threshold := s.overtimeRule(ctx, b); apply {
		// Akhir kerja supir = jam laporan pengembalian (RETURNED), bukan jam admin
		// menekan Selesaikan; tanpa laporan → sekarang.
		now := time.Now().UTC()
		if b.ReturnedAt.Valid {
			now = b.ReturnedAt.Time.UTC()
		}
		if mins := overtimeMinutes(b.EndDate, now, threshold); mins > 0 {
			overtimeMins = mins
			_, _ = s.q.CreateDriverOvertime(ctx, repository.CreateDriverOvertimeParams{
				BookingId:       b.ID,
				DriverId:        b.AssignedDriverId.Int32,
				ScheduledEndAt:  b.EndDate,
				ActualEndAt:     now,
				OvertimeMinutes: mins,
			})
		}
	}

	logAudit(ctx, s.q, actor, "COMPLETE", "Booking", id, "Booking diselesaikan")
	// Sinkronkan pasangan merge SEBELUM cek pelepasan supir di bawah, supaya
	// "booking aktif lain" milik supir ini sudah menghitung status terbaru
	// pasangannya (bukan status ONGOING lama yang bikin supir tidak dilepas).
	s.syncMergedBookingStatus(ctx, id, repository.BookingStatusCOMPLETED, actor)

	// Lepas kepemilikan kendaraan supir bila ia tak punya booking aktif lain;
	// kalau masih ada, pegangan pindah ke booking aktif berikutnya.
	syncDriverHolds(ctx, s.q, b.AssignedDriverId)

	full, _ := s.q.GetBookingByID(ctx, id)
	// Notifikasi penyelesaian + overtime.
	if s.notif != nil {
		s.notif.Notify(full.UserId, "BOOKING_COMPLETED", "Booking selesai",
			"Booking Anda telah selesai", map[string]any{"bookingId": id})
		// Supir tidak bisa menyelesaikan sendiri (admin/pemohon yang menutup).
		s.notifyDriver(ctx, b.AssignedDriverId, "BOOKING_COMPLETED", "Perjalanan selesai",
			bookingLabel(full)+" — telah diselesaikan", id)
		s.notifyRoomBookingKeepers(ctx, full, "BOOKING_COMPLETED", "Booking ruangan selesai",
			"telah diselesaikan", actor.UserID)
		// Booking ruangan langsung memicu prompt rating karena biasanya
		// pemilik booking sendiri yang menyelesaikannya (self-serve, lihat
		// Complete() case EMPLOYEE di atas) - begitu selesai mereka masih di
		// halaman detail booking-nya. Booking kendaraan beda: yang
		// menyelesaikan cuma ADMIN, jadi pemilik booking tidak otomatis
		// balik ke halaman itu - notifikasi eksplisit ini adalah pemantiknya.
		if b.ResourceType == repository.ResourceTypeVEHICLE && b.AssignedDriverId.Valid {
			s.notif.Notify(full.UserId, "RATE_DRIVER_PROMPT", "Beri rating driver",
				"Booking Anda telah selesai - jangan lupa beri rating untuk driver Anda",
				map[string]any{"bookingId": id})
		}
		if overtimeMins > 0 && b.AssignedDriverId.Valid {
			if drv, derr := s.q.GetDriverByID(ctx, b.AssignedDriverId.Int32); derr == nil {
				s.notif.Notify(drv.UserId, "OVERTIME_RECORDED", "Overtime tercatat",
					"Overtime Anda tercatat "+itoa(overtimeMins)+" menit", map[string]any{"bookingId": id})
			}
			s.notif.NotifyAdmins("OVERTIME_RECORDED", "Overtime supir",
				"Overtime supir tercatat pada booking", map[string]any{"bookingId": id})
		}
	}
	out := serializeBookingByID(full)
	s.attachOvertime(ctx, out, id)
	return out, nil
}

func (s *BookingService) RateDriver(ctx context.Context, bookingID int32, req RateDriverRequest, actor AuditActor) (map[string]any, error) {
	userID := int(actor.UserID)
	b, err := s.q.GetBookingByID(ctx, bookingID)
	if err != nil {
		return nil, util.ErrNotFound
	}
	if b.Status != repository.BookingStatusCOMPLETED {
		return nil, util.NewError(400, "can only rate completed bookings", util.ErrBadRequest)
	}
	if int(b.UserId) != userID {
		return nil, util.ErrForbidden
	}
	if b.ResourceType != repository.ResourceTypeVEHICLE {
		return nil, util.NewError(400, "driver rating is only for vehicle bookings", util.ErrBadRequest)
	}
	if !b.AssignedDriverId.Valid {
		return nil, util.NewError(400, "no driver was assigned to this booking", util.ErrBadRequest)
	}
	// Booking yang di-merge (bukan primary) berbagi supir & trip yang sama
	// dengan booking primary - rating cuma diisi sekali, dari sisi primary,
	// supaya supir tidak dinilai dua kali untuk satu perjalanan yang sama.
	if merges, _ := s.q.GetBookingMerges(ctx, bookingID); len(merges) > 0 {
		for _, m := range merges {
			if !m.IsPrimary {
				return nil, util.NewError(400,
					"booking ini digabung (merge) - beri rating dari booking utama #"+itoa(m.OtherBookingID),
					util.ErrBadRequest)
			}
		}
	}
	if _, err = s.q.GetDriverRatingByBooking(ctx, bookingID); err == nil {
		return nil, util.NewError(409, "you have already rated this booking", util.ErrConflict)
	}

	r, err := s.q.CreateDriverRating(ctx, repository.CreateDriverRatingParams{
		BookingId: bookingID,
		DriverId:  b.AssignedDriverId.Int32,
		RatedById: int32(userID),
		Rating:    req.Rating,
		Review:    sql.NullString{String: req.Review, Valid: req.Review != ""},
	})
	if err != nil {
		return nil, err
	}
	// Rating adalah langkah terakhir alur booking kendaraan, jadi ikut dicatat
	// supaya timeline menutup sampai selesai (frontend sudah punya entri
	// "Rating Diberikan" yang sebelumnya tidak pernah terpakai).
	logAudit(ctx, s.q, actor, "RATE_DRIVER", "Booking", bookingID,
		"Supir dinilai "+itoa(int32(req.Rating))+" bintang")
	// Supir sengaja TIDAK diberi notifikasi: nilai rating hanya boleh dilihat
	// admin & pemberinya (lihat canViewRating).
	return map[string]any{
		"id":        r.ID,
		"bookingId": r.BookingId,
		"driverId":  r.DriverId,
		"rating":    r.Rating,
		"review":    nullStr(r.Review),
		"createdAt": r.CreatedAt,
	}, nil
}

func (s *BookingService) GetDriverRatings(ctx context.Context, driverID int32) (map[string]any, error) {
	ratings, err := s.q.GetDriverRatings(ctx, driverID)
	if err != nil {
		return nil, err
	}
	var total float64
	items := make([]map[string]any, len(ratings))
	for i, r := range ratings {
		total += float64(r.Rating)
		items[i] = map[string]any{
			"id":        r.ID,
			"rating":    r.Rating,
			"review":    nullStr(r.Review),
			"ratedBy":   map[string]any{"id": r.RatedById, "name": r.RatedByName},
			"createdAt": r.CreatedAt,
		}
	}
	var avg any
	if len(ratings) > 0 {
		avg = total / float64(len(ratings))
	}
	return map[string]any{
		"driverId":      driverID,
		"totalRatings":  len(ratings),
		"averageRating": avg,
		"ratings":       items,
	}, nil
}

// GetPendingDriverRatings lists the current user's COMPLETED vehicle bookings
// that still need a driver rating - powers the reminder modal shown on
// login (see §"rate driver reminder" feature: notification is the passive
// nudge, this endpoint is what actually drives the modal's content/count).
func (s *BookingService) GetPendingDriverRatings(ctx context.Context, userID int32) ([]map[string]any, error) {
	rows, err := s.q.GetPendingDriverRatings(ctx, userID)
	if err != nil {
		return nil, err
	}
	out := make([]map[string]any, len(rows))
	for i, r := range rows {
		out[i] = map[string]any{
			"bookingId":    r.BookingId,
			"resourceName": r.ResourceName,
			"driverName":   r.DriverName,
			"startDate":    r.StartDate,
			"endDate":      r.EndDate,
			"returnedAt":   nullTime(r.ReturnedAt),
		}
	}
	return out, nil
}

// canViewRating: nilai rating (bintang & ulasan) hanya boleh dilihat ADMIN dan
// pemberinya. Yang boleh memberi rating hanya pemilik booking, jadi pemilik
// booking = pemberi rating. Supir, penjaga ruangan, dan penumpang lain tidak
// boleh melihat nilainya.
func canViewRating(b repository.GetBookingByIDRow, callerID int32, callerRole string) bool {
	return callerRole == "ADMIN" || b.UserId == callerID
}

func (s *BookingService) checkCanViewRating(ctx context.Context, bookingID, callerID int32, callerRole string) error {
	b, err := s.q.GetBookingByID(ctx, bookingID)
	if err != nil {
		return util.ErrNotFound
	}
	if !canViewRating(b, callerID, callerRole) {
		return util.NewError(403, "rating hanya dapat dilihat admin dan pemberi rating", util.ErrForbidden)
	}
	return nil
}

// GetBookingDriverRating returns the rating submitted for a single booking, or a 404
// error when the booking has not been rated. Kept lightweight so the FE can poll it
// to decide between "beri rating" prompt and showing the submitted rating.
// Hanya admin & pemberi rating (pemilik booking) - lainnya 403.
func (s *BookingService) GetBookingDriverRating(ctx context.Context, bookingID, callerID int32, callerRole string) (map[string]any, error) {
	if err := s.checkCanViewRating(ctx, bookingID, callerID, callerRole); err != nil {
		return nil, err
	}
	r, err := s.q.GetDriverRatingByBooking(ctx, bookingID)
	if err != nil {
		return nil, util.NewError(404, "booking has not been rated", util.ErrNotFound)
	}
	return map[string]any{
		"id":        r.ID,
		"bookingId": r.BookingId,
		"driverId":  r.DriverId,
		"rating":    r.Rating,
		"review":    nullStr(r.Review),
		"createdAt": r.CreatedAt,
	}, nil
}

// GetRoomRatings returns every rating attributed to this room keeper, across
// all rooms they're responsible for.
func (s *BookingService) GetRoomRatings(ctx context.Context, roomKeeperID int32) (map[string]any, error) {
	ratings, err := s.q.GetRoomRatings(ctx, roomKeeperID)
	if err != nil {
		return nil, err
	}
	var total float64
	items := make([]map[string]any, len(ratings))
	for i, r := range ratings {
		total += float64(r.Rating)
		items[i] = map[string]any{
			"id":        r.ID,
			"rating":    r.Rating,
			"review":    nullStr(r.Review),
			"ratedBy":   map[string]any{"id": r.RatedById, "name": r.RatedByName},
			"createdAt": r.CreatedAt,
		}
	}
	var avg any
	if len(ratings) > 0 {
		avg = total / float64(len(ratings))
	}
	return map[string]any{
		"roomKeeperId":  roomKeeperID,
		"totalRatings":  len(ratings),
		"averageRating": avg,
		"ratings":       items,
	}, nil
}

// GetBookingRoomRating returns the room rating submitted for a single booking, or a
// 404 error when the booking has not been rated - mirrors GetBookingDriverRating.
func (s *BookingService) GetBookingRoomRating(ctx context.Context, bookingID, callerID int32, callerRole string) (map[string]any, error) {
	if err := s.checkCanViewRating(ctx, bookingID, callerID, callerRole); err != nil {
		return nil, err
	}
	r, err := s.q.GetRoomRatingByBooking(ctx, bookingID)
	if err != nil {
		return nil, util.NewError(404, "booking has not been rated", util.ErrNotFound)
	}
	return map[string]any{
		"id":           r.ID,
		"bookingId":    r.BookingId,
		"roomId":       r.RoomId,
		"roomKeeperId": nullInt32(r.RoomKeeperId),
		"rating":       r.Rating,
		"review":       nullStr(r.Review),
		"createdAt":    r.CreatedAt,
	}, nil
}

func (s *BookingService) GetApprovalLog(ctx context.Context, bookingID int32) (any, error) {
	if _, err := s.q.GetBookingByID(ctx, bookingID); err != nil {
		return nil, util.ErrNotFound
	}
	logs, err := s.q.GetApprovalLogs(ctx, bookingID)
	if err != nil {
		return nil, err
	}
	out := make([]map[string]any, len(logs))
	for i, l := range logs {
		out[i] = map[string]any{
			"id":        l.ID,
			"approver":  map[string]any{"id": l.ApproverId, "name": l.ApproverName},
			"action":    string(l.Action),
			"note":      nullStr(l.Note),
			"createdAt": l.CreatedAt,
		}
	}
	return out, nil
}

func (s *BookingService) MarkOverdue(ctx context.Context) (int, error) {
	// Sengaja delegasi ke helper yang sama dengan List(), supaya sweep yang
	// dipicu cron dan sweep yang dipicu pembukaan daftar booking menghasilkan
	// jejak audit yang identik - bukan dua jalur dengan perilaku beda.
	return s.sweepStaleBookings(ctx), nil
}

func (s *BookingService) SubstituteResource(ctx context.Context, id int32, req SubstituteResourceRequest, actor AuditActor) (map[string]any, error) {
	b, err := s.q.GetBookingByID(ctx, id)
	if err != nil {
		return nil, util.ErrNotFound
	}
	if b.Status != repository.BookingStatusPENDING {
		return nil, util.NewError(409, "resource substitution only allowed for PENDING bookings", util.ErrConflict)
	}
	if req.ResourceID == b.ResourceId {
		return nil, util.NewError(400, "new resource is the same as the current resource", util.ErrBadRequest)
	}

	newResource, err := s.q.GetResourceByID(ctx, req.ResourceID)
	if err != nil {
		return nil, util.NewError(404, "resource not found", util.ErrNotFound)
	}
	if newResource.Type != b.ResourceType {
		return nil, util.NewError(400, "resource type mismatch: cannot substitute with a different resource type", util.ErrBadRequest)
	}
	if newResource.Status == repository.ResourceStatusMAINTENANCE {
		return nil, util.NewError(409, "new resource is currently under maintenance", util.ErrConflict)
	}
	if newResource.Type == repository.ResourceTypeROOM {
		if err := requireRoomHasKeeper(ctx, s.q, req.ResourceID); err != nil {
			return nil, err
		}
	}

	count, _ := s.q.CheckBookingConflict(ctx, repository.CheckBookingConflictParams{
		ResourceId: req.ResourceID,
		CheckStart:  b.StartDate,
		CheckEnd:    b.EndDate,
	})
	if count > 0 {
		return nil, util.NewError(409, "new resource has a schedule conflict in this period", util.ErrConflict)
	}

	// Kendaraan yang ditugaskan ikut pindah & asal dicatat (B6: dulu hanya
	// resourceId yang berubah — supir memegang dan bentrok dicek di kendaraan
	// lama, penanda "Dialihkan" kosong).
	var newVehicleID sql.NullInt32
	if vid, verr := s.q.GetVehicleIDByResourceID(ctx, req.ResourceID); verr == nil {
		newVehicleID = sql.NullInt32{Int32: vid, Valid: true}
	}
	if err = s.q.SubstituteBookingResource(ctx, id, req.ResourceID, newVehicleID); err != nil {
		return nil, err
	}

	note := req.Note
	if note == "" {
		note = "Resource dialihkan oleh admin"
	}
	logAudit(ctx, s.q, actor, "SUBSTITUTE_RESOURCE", "Booking", id, note)

	full, _ := s.q.GetBookingByID(ctx, id)
	// Notifikasi: resource dialihkan → pemohon.
	if s.notif != nil {
		s.notif.Notify(b.UserId, "BOOKING_SUBSTITUTED", "Resource dialihkan",
			"Kendaraan/ruangan booking Anda dialihkan admin", map[string]any{"bookingId": id})
		// Supir tetap, kendaraannya berganti.
		s.notifyDriver(ctx, full.AssignedDriverId, "BOOKING_SUBSTITUTED", "Kendaraan diganti",
			bookingLabel(full)+" — kendaraan diganti dari "+b.ResourceName, id)
		// Ruangan diganti: penjaga ruangan lama lepas, penjaga ruangan baru menerima.
		s.notifyRoomBookingKeepers(ctx, b, "BOOKING_SUBSTITUTED", "Ruangan diganti",
			"dipindahkan ke "+full.ResourceName+", tidak lagi di ruangan Anda", 0)
		s.notifyRoomBookingKeepers(ctx, full, "NEW_BOOKING", "Booking ruangan masuk",
			"dialihkan dari "+b.ResourceName+", menunggu persetujuan admin", 0)
	}
	return serializeBookingByID(full), nil
}

func (s *BookingService) GetActivity(ctx context.Context, id int32, callerID int, callerRole string) (any, error) {
	b, err := s.q.GetBookingByID(ctx, id)
	if err != nil {
		return nil, util.ErrNotFound
	}
	// Akses disamakan dengan GetByID: admin/room-keeper bebas, employee hanya
	// pemilik, driver hanya yang ditugaskan. (Sebelumnya cuma admin/pemilik →
	// driver kena 403 dan timeline hilang di detail booking.)
	if callerRole == "EMPLOYEE" && !employeeCanView(ctx, s.q, b, int32(callerID)) {
		return nil, util.ErrForbidden
	}
	if callerRole == "DRIVER" {
		d, dErr := s.q.GetDriverByUserID(ctx, int32(callerID))
		if dErr != nil || !b.AssignedDriverId.Valid || b.AssignedDriverId.Int32 != d.ID {
			return nil, util.ErrForbidden
		}
	}
	rows, err := s.q.GetBookingActivity(ctx, id)
	if err != nil {
		return nil, err
	}
	seeRating := canViewRating(b, int32(callerID), callerRole)
	out := make([]map[string]any, len(rows))
	for i, r := range rows {
		desc := nullStr(r.Description)
		// Deskripsi rating memuat nilai bintang - disembunyikan dari selain
		// admin & pemberi rating (entri timeline-nya tetap ada).
		if !seeRating && (r.Action == "RATE_DRIVER" || r.Action == "RATE_ROOM") {
			desc = nil
		}
		out[i] = map[string]any{
			"id":          r.ID,
			"action":      r.Action,
			"description": desc,
			"actor":       nullStr(r.UserName),
			"createdAt":   r.CreatedAt,
		}
	}
	return out, nil
}

func (s *BookingService) MergeBookings(ctx context.Context, primaryID int32, req MergeBookingRequest, actor AuditActor) (map[string]any, error) {
	adminID := int(actor.UserID)
	if primaryID == req.TargetBookingID {
		return nil, util.NewError(400, "cannot merge a booking with itself", util.ErrBadRequest)
	}

	primary, err := s.q.GetBookingByID(ctx, primaryID)
	if err != nil {
		return nil, util.NewError(404, "primary booking not found", util.ErrNotFound)
	}
	target, err := s.q.GetBookingByID(ctx, req.TargetBookingID)
	if err != nil {
		return nil, util.NewError(404, "target booking not found", util.ErrNotFound)
	}

	allowedStatuses := map[repository.BookingStatus]bool{
		repository.BookingStatusAPPROVED: true,
		repository.BookingStatusPENDING:  true,
	}
	if !allowedStatuses[primary.Status] {
		return nil, util.NewError(409, "primary booking must be PENDING or APPROVED", util.ErrConflict)
	}
	if !allowedStatuses[target.Status] {
		return nil, util.NewError(409, "target booking must be PENDING or APPROVED", util.ErrConflict)
	}
	if primary.ResourceType != repository.ResourceTypeVEHICLE {
		return nil, util.NewError(400, "merge is only supported for vehicle bookings", util.ErrBadRequest)
	}
	if target.ResourceType != repository.ResourceTypeVEHICLE {
		return nil, util.NewError(400, "target booking must also be a vehicle booking", util.ErrBadRequest)
	}

	alreadyMerged, _ := s.q.CheckBookingAlreadyMerged(ctx, primaryID, req.TargetBookingID)
	if alreadyMerged {
		return nil, util.NewError(409, "these bookings are already merged", util.ErrConflict)
	}
	// Booking yang masih PENDING ikut disetujui saat digabung (lihat
	// approveMergedBooking), jadi aturan "booking milik sendiri harus
	// disetujui admin lain" berlaku juga di sini - dicek sebelum mengubah apa pun.
	for _, b := range []repository.GetBookingByIDRow{primary, target} {
		if b.Status == repository.BookingStatusPENDING && int(b.UserId) == adminID {
			return nil, util.ErrSelfApproval
		}
	}

	// Determine effective time window for the primary booking.
	// Default: union of both bookings (earliest start, latest end).
	// Admin may override via request body.
	effectiveStart := primary.StartDate
	if target.StartDate.Before(effectiveStart) {
		effectiveStart = target.StartDate
	}
	effectiveEnd := primary.EndDate
	if target.EndDate.After(effectiveEnd) {
		effectiveEnd = target.EndDate
	}
	if req.StartDate != nil {
		effectiveStart = *req.StartDate
	}
	if req.EndDate != nil {
		effectiveEnd = *req.EndDate
	}
	if !effectiveEnd.After(effectiveStart) {
		return nil, util.NewError(400, "effective end date must be after start date", util.ErrBadRequest)
	}

	// Check that the expanded time window doesn't conflict with another booking on the same resource.
	conflictCount, _ := s.q.CheckBookingConflict(ctx, repository.CheckBookingConflictParams{
		ResourceId: primary.ResourceId,
		CheckStart:  effectiveStart,
		CheckEnd:    effectiveEnd,
		ExcludeID:  sql.NullInt32{Int32: primaryID, Valid: true},
	})
	// The TARGET booking is the merge partner, not a real conflict. When target and
	// primary share the same resource (merging into the same vehicle) the target is
	// counted by CheckBookingConflict (which only excludes the primary) — discount it.
	if conflictCount > 0 &&
		target.ResourceId == primary.ResourceId &&
		target.StartDate.Before(effectiveEnd) &&
		target.EndDate.After(effectiveStart) {
		conflictCount--
	}
	if conflictCount > 0 {
		return nil, util.NewError(409, "the merged time window conflicts with another booking on this resource", util.ErrConflict)
	}

	// Update primary booking's time window if it changed.
	if !effectiveStart.Equal(primary.StartDate) || !effectiveEnd.Equal(primary.EndDate) {
		if err = s.q.UpdateBookingDates(ctx, primaryID, effectiveStart, effectiveEnd); err != nil {
			return nil, err
		}
	}

	// Supir utama SEBELUM (mungkin) diganti — ikut diselaraskan setelah merge.
	origPrimaryDriver := primary.AssignedDriverId

	// Update primary booking's driver if requested
	if req.DriverID != nil {
		drv, dErr := s.q.GetDriverByID(ctx, *req.DriverID)
		if dErr != nil || !drv.IsActive || !drv.UserIsActive {
			return nil, util.NewError(400, "supir yang dipilih tidak aktif", util.ErrBadRequest)
		}
		// Supir baru tidak boleh sedang bertugas di trip lain yang bentrok
		// (pasangan merge - termasuk booking yang sedang digabung - dikecualikan).
		if ids, cErr := s.q.ListDriverConflictBookingIDs(ctx, *req.DriverID, effectiveStart, effectiveEnd, primaryID); cErr == nil {
			partners := map[int32]bool{req.TargetBookingID: true}
			if merges, _ := s.q.GetBookingMerges(ctx, primaryID); len(merges) > 0 {
				for _, m := range merges {
					partners[m.OtherBookingID] = true
				}
			}
			for _, cid := range ids {
				if !partners[cid] {
					return nil, util.NewError(409,
						"supir ini sudah ditugaskan di booking lain yang bentrok jadwalnya", util.ErrConflict)
				}
			}
		}
		driverID := sql.NullInt32{Int32: *req.DriverID, Valid: true}
		// Hanya supir yang berganti - kendaraan trip utama tetap (B9: dulu
		// diambil dari kendaraan yang sedang dipegang supir baru, sehingga
		// kosong bila supir itu belum memegang kendaraan).
		vehicleID := primary.AssignedVehicleId
		if !vehicleID.Valid {
			if vid, verr := s.q.GetVehicleIDByResourceID(ctx, primary.ResourceId); verr == nil {
				vehicleID = sql.NullInt32{Int32: vid, Valid: true}
			}
		}
		_, err = s.q.AssignVehicleToBooking(ctx, repository.AssignVehicleToBookingParams{
			ID:                primaryID,
			AssignedDriverId:  driverID,
			AssignedVehicleId: vehicleID,
		})
		if err != nil {
			return nil, err
		}
		primary.AssignedDriverId = driverID
		primary.AssignedVehicleId = vehicleID
	}

	// Move the merged (target) booking onto the PRIMARY's vehicle/resource so both
	// bookings ride ONE vehicle (hemat kendaraan): resourceId follows the primary
	// (target's original vehicle is freed on the calendar) and driver/vehicle are
	// inherited from the primary when it has them. Done BEFORE creating the merge
	// record so a failure here doesn't leave an "already merged" state; the update
	// is idempotent (re-running keeps resourceId + originalResourceId stable).
	driverID := int32(0)
	vehicleID := int32(0)
	if primary.AssignedDriverId.Valid {
		driverID = primary.AssignedDriverId.Int32
	}
	if primary.AssignedVehicleId.Valid {
		vehicleID = primary.AssignedVehicleId.Int32
	}
	if err = s.q.InheritMergeResourceDriverVehicle(ctx,
		req.TargetBookingID,
		primary.ResourceId,
		driverID, vehicleID,
		primary.AssignedDriverId.Valid, primary.AssignedVehicleId.Valid,
	); err != nil {
		return nil, err
	}

	// Samakan jendela waktu TARGET dengan window gabungan, agar tidak tertinggal
	// booking di tanggal lama (yang bikin kalender menampilkan dua jadwal).
	if err = s.q.UpdateBookingDates(ctx, req.TargetBookingID, effectiveStart, effectiveEnd); err != nil {
		return nil, err
	}

	merge, err := s.q.CreateBookingMerge(ctx, primaryID, req.TargetBookingID, int32(adminID), req.Reason)
	if err != nil {
		return nil, err
	}
	// Supir lama booking target (bila sudah APPROVED) atau supir utama yang
	// diganti bisa kehilangan booking aktifnya → selaraskan pegangannya.
	syncDriverHolds(ctx, s.q, target.AssignedDriverId, origPrimaryDriver, primary.AssignedDriverId)

	desc := "Booking digabung dengan #" + itoa(req.TargetBookingID)
	if req.Reason != "" {
		desc += ": " + req.Reason
	}
	logAudit(ctx, s.q, actor, "MERGE", "Booking", primaryID, desc)
	logAudit(ctx, s.q, actor, "MERGE", "Booking", req.TargetBookingID,
		"Booking digabung ke booking utama #"+itoa(primaryID))

	// Notifikasi: pemilik booking sekunder & supir trip utama.
	if s.notif != nil {
		s.notif.Notify(target.UserId, "BOOKING_MERGED", "Booking digabung",
			"Booking Anda digabung ke trip lain", map[string]any{"bookingId": req.TargetBookingID})
		s.notifyDriver(ctx, primary.AssignedDriverId, "BOOKING_MERGED", "Trip digabung",
			bookingLabel(primary)+" — ada booking tambahan digabung ke trip Anda", primaryID)
		// Supir booking yang digabung kehilangan tripnya (ikut trip utama).
		if target.AssignedDriverId.Valid &&
			(!primary.AssignedDriverId.Valid || target.AssignedDriverId.Int32 != primary.AssignedDriverId.Int32) {
			s.notifyDriver(ctx, target.AssignedDriverId, "BOOKING_MERGED", "Trip digabung",
				bookingLabel(target)+" — digabung ke trip supir lain, Anda tidak jadi bertugas", req.TargetBookingID)
		}
		// Supir trip utama diganti saat merge.
		if origPrimaryDriver.Valid &&
			(!primary.AssignedDriverId.Valid || origPrimaryDriver.Int32 != primary.AssignedDriverId.Int32) &&
			(!target.AssignedDriverId.Valid || origPrimaryDriver.Int32 != target.AssignedDriverId.Int32) {
			s.notifyDriver(ctx, origPrimaryDriver, "BOOKING_CANCELLED", "Penugasan dipindahkan",
				bookingLabel(primary)+" — dialihkan ke supir lain, Anda tidak jadi bertugas", primaryID)
		}
	}

	// Booking yang digabung tidak lagi menunggu: yang masih PENDING langsung
	// disetujui di sini. Dulu web/mobile memanggil approve terpisah setelah
	// merge - bila panggilan kedua itu gagal, booking tertinggal "Menunggu"
	// padahal sudah tergabung.
	// Peringatan kapasitas (sama seperti Approve): total penumpang trip
	// gabungan melebihi kursi kendaraan utama.
	warningMsg := ""
	if primary.AssignedVehicleId.Valid {
		if v, verr := s.q.GetVehicleByID(ctx, primary.AssignedVehicleId.Int32); verr == nil {
			others, _ := s.q.GetOverlappingPassengerCount(ctx, repository.GetOverlappingPassengerCountParams{
				AssignedVehicleId: primary.AssignedVehicleId,
				CheckStart:        effectiveStart,
				CheckEnd:          effectiveEnd,
				ExcludeID:         req.TargetBookingID,
			})
			if int(others)+int(target.PassengerCount) > int(v.Capacity) {
				warningMsg = "Warning: Vehicle capacity overload! (Remaining capacity is negative). Please substitute vehicle if needed."
			}
		}
	}

	approved := []int32{}
	if primary.Status == repository.BookingStatusPENDING &&
		s.approveMergedBooking(ctx, primaryID, req.TargetBookingID, true, actor) {
		approved = append(approved, primaryID)
	}
	if target.Status == repository.BookingStatusPENDING &&
		s.approveMergedBooking(ctx, req.TargetBookingID, primaryID, false, actor) {
		approved = append(approved, req.TargetBookingID)
	}

	return map[string]any{
		"mergeId":            merge.ID,
		"primaryBookingId":   merge.PrimaryBookingId,
		"mergedBookingId":    merge.MergedBookingId,
		"approvedBookingIds": approved,
		"warning":            warningMsg,
		"mergedBy":           adminID,
		"reason":             nullStr(merge.Reason),
		"effectiveStartDate": effectiveStart,
		"effectiveEndDate":   effectiveEnd,
		"createdAt":          merge.CreatedAt,
	}, nil
}

// approveMergedBooking menyetujui booking PENDING yang baru saja digabung
// dengan [otherID]. Jadwal, kendaraan, dan supirnya sudah divalidasi oleh
// MergeBookings (booking yang digabung mengikuti trip utama), jadi tidak
// mengulang semua pengecekan Approve. Mengembalikan true bila berubah ke
// APPROVED. Supir hanya diberi tahu untuk booking utama - supir trip utama
// sudah mendapat notifikasi BOOKING_MERGED untuk booking yang digabung.
func (s *BookingService) approveMergedBooking(ctx context.Context, id, otherID int32, isPrimary bool, actor AuditActor) bool {
	if _, err := s.q.ApproveBooking(ctx, repository.ApproveBookingParams{
		ID:           id,
		ApprovedById: sql.NullInt32{Int32: actor.UserID, Valid: true},
	}); err != nil {
		return false // sudah tidak PENDING (mis. disetujui admin lain bersamaan)
	}
	note := "Disetujui otomatis karena digabung dengan booking #" + itoa(otherID)
	_, _ = s.q.CreateApprovalLog(ctx, repository.CreateApprovalLogParams{
		BookingId:  id,
		ApproverId: actor.UserID,
		Action:     repository.ApprovalActionAPPROVED,
		Note:       sql.NullString{String: note, Valid: true},
	})
	logAudit(ctx, s.q, actor, "APPROVE", "Booking", id, "Booking disetujui: "+note)

	full, err := s.q.GetBookingByID(ctx, id)
	if err != nil {
		return true
	}
	syncDriverHolds(ctx, s.q, full.AssignedDriverId)
	if s.notif != nil {
		s.notif.Notify(full.UserId, "BOOKING_APPROVED", "Booking disetujui",
			"Booking Anda telah disetujui (digabung dengan trip lain)", map[string]any{"bookingId": id})
		s.notifyPassengers(ctx, id, "BOOKING_APPROVED", "Perjalanan disetujui",
			"Perjalanan yang Anda ikuti disetujui: "+bookingLabel(full)+".")
		if isPrimary {
			s.notifyDriver(ctx, full.AssignedDriverId, "NEW_BOOKING", "Booking disetujui",
				driverTripLabel(full)+" — disetujui, Anda bertugas", id)
		}
	}
	return true
}

func (s *BookingService) GetMergeInfo(ctx context.Context, id int32, callerID int, callerRole string) (any, error) {
	b, err := s.q.GetBookingByID(ctx, id)
	if err != nil {
		return nil, util.ErrNotFound
	}
	if callerRole == "EMPLOYEE" && !employeeCanView(ctx, s.q, b, int32(callerID)) {
		return nil, util.ErrForbidden
	}
	if callerRole == "DRIVER" {
		d, dErr := s.q.GetDriverByUserID(ctx, int32(callerID))
		if dErr != nil || !b.AssignedDriverId.Valid || b.AssignedDriverId.Int32 != d.ID {
			return nil, util.ErrForbidden
		}
	}

	merges, err := s.q.GetBookingMerges(ctx, id)
	if err != nil {
		return nil, err
	}
	out := make([]map[string]any, len(merges))
	for i, m := range merges {
		out[i] = map[string]any{
			"mergeId":          m.ID,
			"primaryBookingId": m.PrimaryBookingID,
			"mergedBookingId":  m.MergedBookingID,
			"isPrimary":        m.IsPrimary,
			"mergedBy":         m.MergedByName,
			"reason":           nullStr(m.Reason),
			"createdAt":        m.CreatedAt,
			"linkedBooking": map[string]any{
				"bookingId":  m.OtherBookingID,
				"userId":     m.OtherUserID,
				"userName":   m.OtherUserName,
				"employeeId": m.OtherEmployeeID,
				"department": m.OtherDepartment,
				"purpose":    m.OtherPurpose,
			},
		}
	}
	return out, nil
}

func (s *BookingService) SubmitReturnReport(
	ctx context.Context,
	bookingID int32,
	note, location string,
	odometer *int32,
	actor AuditActor,
) error {
	userID := int(actor.UserID)
	b, err := s.q.GetBookingByID(ctx, bookingID)
	if err != nil {
		return util.ErrNotFound
	}
	if b.ResourceType != repository.ResourceTypeVEHICLE {
		return util.NewError(400, "return report only applies to vehicle bookings", util.ErrBadRequest)
	}
	if b.Status != repository.BookingStatusONGOING && b.Status != repository.BookingStatusOVERDUE {
		return util.NewError(409, "booking must be ONGOING or OVERDUE to submit return report", util.ErrForbidden)
	}

	d, err := s.q.GetDriverByUserID(ctx, int32(userID))
	if err != nil || !b.AssignedDriverId.Valid || b.AssignedDriverId.Int32 != d.ID {
		return util.ErrForbidden
	}

	if _, err = s.q.GetReturnReport(ctx, bookingID); err == nil {
		return util.NewError(409, "return report already submitted for this booking", util.ErrConflict)
	}
	// Odometer akhir trip harus data faktual - minimal sama dengan odometer
	// awal trip ini sendiri (dicatat saat Start()), supaya jaraknya tidak
	// pernah negatif.
	if odometer != nil && b.OdometerStart.Valid && *odometer < b.OdometerStart.Int32 {
		return util.NewError(400,
			"odometer tidak boleh kurang dari odometer awal trip ini ("+itoa(b.OdometerStart.Int32)+" km)",
			util.ErrBadRequest)
	}
	// ...dan tidak kurang dari odometer kendaraan saat ini (bisa sudah maju di
	// tengah trip lewat pengisian BBM / voucher).
	if odometer != nil && b.AssignedVehicleId.Valid {
		if v, verr := s.q.GetVehicleByID(ctx, b.AssignedVehicleId.Int32); verr == nil && *odometer < v.CurrentOdometer {
			return util.NewError(400,
				"odometer akhir tidak boleh kurang dari odometer kendaraan saat ini ("+itoa(v.CurrentOdometer)+" km)",
				util.ErrBadRequest)
		}
	}

	var odo sql.NullInt32
	if odometer != nil {
		odo = sql.NullInt32{Int32: *odometer, Valid: true}
	}
	if _, err = s.q.CreateReturnReport(ctx, bookingID, int32(userID), note, location, odo); err != nil {
		return err
	}
	// Odometer kendaraan sebelumnya cuma maju lewat catatan isi BBM - laporan
	// pengembalian trip punya bacaan odometer sendiri yang sama faktualnya,
	// jadi harus ikut memajukan currentOdometer kendaraan (GREATEST-guarded,
	// tidak akan pernah memundurkan).
	if odometer != nil && b.AssignedVehicleId.Valid {
		_, _ = s.q.UpdateVehicleOdometer(ctx, repository.UpdateVehicleOdometerParams{
			ID: b.AssignedVehicleId.Int32, CurrentOdometer: *odometer,
		})
	}

	// Laporan masuk = kendaraan sudah kembali di kantor → RETURNED ("Sudah
	// Kembali"). Keputusan pemilik (2026-10-05): kendaraan & supir LANGSUNG
	// bebas untuk booking lain; admin tinggal menyelesaikan secara
	// administratif. Lembur dihitung sampai jam laporan ini (returnedAt).
	if _, err := s.q.MarkBookingReturned(ctx, bookingID); err != nil {
		return err
	}
	s.syncMergedBookingStatus(ctx, bookingID, repository.BookingStatusRETURNED, actor)
	syncResourceStatus(ctx, s.q, b.ResourceId, false)
	syncDriverHolds(ctx, s.q, b.AssignedDriverId)

	returnDesc := "Supir mengirim laporan pengembalian - kendaraan sudah kembali"
	if odometer != nil {
		returnDesc += " (odometer akhir " + itoa(*odometer) + " km)"
	}
	logAudit(ctx, s.q, actor, "SUBMIT_RETURN_REPORT", "Booking", bookingID, returnDesc)
	// Notifikasi: admin (perlu menyelesaikan) + pemohon.
	if s.notif != nil {
		label := bookingLabel(b)
		s.notif.NotifyAdmins("RETURN_REPORT", "Kendaraan sudah kembali",
			label+" — laporan pengembalian masuk, siap diselesaikan", map[string]any{"bookingId": bookingID})
		s.notif.Notify(b.UserId, "RETURN_REPORT", "Kendaraan sudah kembali",
			label+" — supir sudah mengembalikan kendaraan", map[string]any{"bookingId": bookingID})
	}
	return nil
}

func (s *BookingService) GetReturnReport(ctx context.Context, bookingID int32, callerID int, callerRole string) (map[string]any, error) {
	b, err := s.q.GetBookingByID(ctx, bookingID)
	if err != nil {
		return nil, util.ErrNotFound
	}

	if callerRole == "DRIVER" {
		d, dErr := s.q.GetDriverByUserID(ctx, int32(callerID))
		if dErr != nil || !b.AssignedDriverId.Valid || b.AssignedDriverId.Int32 != d.ID {
			return nil, util.ErrForbidden
		}
	} else if callerRole == "EMPLOYEE" {
		if !employeeCanView(ctx, s.q, b, int32(callerID)) {
			return nil, util.ErrForbidden
		}
	} else if callerRole != "ADMIN" && callerRole != "ROOM_KEEPER" {
		return nil, util.ErrForbidden
	}

	report, err := s.q.GetReturnReport(ctx, bookingID)
	if err != nil {
		return nil, util.ErrNotFound
	}

	attachments, _ := s.q.ListAttachmentsByBooking(ctx, sql.NullInt32{Int32: bookingID, Valid: true})
	photos := make([]map[string]any, 0)
	for _, a := range attachments {
		if a.Description.Valid && a.Description.String == "return_photo" {
			fp := a.FilePath
			if !strings.HasPrefix(fp, "/uploads/") {
				fp = "/uploads/" + fp
			}
			photos = append(photos, map[string]any{
				"id":       a.ID,
				"filePath": fp,
				"fileName": a.FileName,
				"fileType": a.FileType,
			})
		}
	}

	out := map[string]any{
		"id":            report.ID,
		"bookingId":     report.BookingId,
		"submittedBy":   map[string]any{"id": report.SubmittedById, "name": report.SubmitterName},
		"note":          report.Note,
		"location":      report.Location,
		"odometer":      nil,
		"submittedAt":   report.SubmittedAt,
		"photos":        photos,
	}
	if report.Odometer.Valid {
		out["odometer"] = report.Odometer.Int32
	}
	return out, nil
}

func itoa(n int32) string {
	return strconv.FormatInt(int64(n), 10)
}

