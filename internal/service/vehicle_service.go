package service

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"booking-system-api/internal/repository"
	"booking-system-api/internal/util"
)

type VehicleService struct {
	q       repository.ExtendedQuerier
	db      *sql.DB // transaksi koreksi odometer turun (buku saldo BBM)
	publish Publisher
}

func NewVehicleService(db *sql.DB) *VehicleService {
	return &VehicleService{q: repository.New(db), db: db}
}

type CreateVehicleRequest struct {
	Name            string `json:"name"            validate:"required"`
	PlateNumber     string `json:"plateNumber"     validate:"required"`
	Brand           string `json:"brand"           validate:"required"`
	Model           string `json:"model"           validate:"required"`
	Year            int16  `json:"year"            validate:"required"`
	CurrentOdometer int32  `json:"currentOdometer"`
	CategoryID      int32  `json:"categoryId"      validate:"required"`
	Capacity        int16  `json:"capacity"        validate:"required,min=1"`
	EnergyType      string `json:"energyType"      validate:"omitempty,oneof=BBM LISTRIK HYBRID"`
	VehicleOwnershipInput
}

type UpdateVehicleRequest struct {
	Name            string `json:"name"        validate:"required"`
	PlateNumber     string `json:"plateNumber" validate:"required"`
	Brand           string `json:"brand"       validate:"required"`
	Model           string `json:"model"       validate:"required"`
	Year            int16  `json:"year"        validate:"required"`
	CurrentOdometer int32  `json:"currentOdometer"`
	CategoryID      int32  `json:"categoryId"  validate:"required"`
	Capacity        int16  `json:"capacity"    validate:"required,min=1"`
	EnergyType      string `json:"energyType"  validate:"omitempty,oneof=BBM LISTRIK HYBRID"`
	VehicleOwnershipInput
}

// CorrectOdometerRequest: koreksi manual odometer kendaraan oleh admin
// (salah input / odometer diganti / data awal keliru). Alasan wajib karena
// odometer menentukan hak saldo BBM.
type CorrectOdometerRequest struct {
	Odometer int32  `json:"odometer" validate:"min=0"`
	Reason   string `json:"reason"   validate:"max=500"`
}

type UpdateStatusRequest struct {
	Status string `json:"status" validate:"required,oneof=AVAILABLE MAINTENANCE INACTIVE"`
}

func serializeVehicleRow(v repository.ListVehiclesRow, spdActive bool) map[string]any {
	return map[string]any{
		"id":              v.ID,
		"resourceId":      v.ResourceId,
		"name":            v.ResourceName,
		"plateNumber":     v.PlateNumber,
		"brand":           v.Brand,
		"model":           v.Model,
		"year":            v.Year,
		"currentOdometer": v.CurrentOdometer,
		"capacity":        v.Capacity,
		"category":        map[string]any{"id": v.CategoryId, "name": v.CategoryName},
		"status":          string(v.ResourceStatus),
		"photoUrl":        nullStr(v.PhotoUrl),
		"energyType":      string(v.EnergyType),
		// true bila kendaraan sedang diklaim SPD hari ini (lihat
		// GetVehicleIDsWithActiveSpd) - dipakai badge "Digunakan SPD" di
		// picker/list, terpisah dari status resource (AVAILABLE/IN_USE/dst)
		// yang tidak membedakan sebab pemakaiannya.
		"isSpdActive": spdActive,
		"fixedDriver": fixedDriverField(v.FixedDriverId, v.FixedDriverName),
	}
}

func serializeVehicleByID(v repository.GetVehicleByIDRow, spdActive bool) map[string]any {
	return map[string]any{
		"id":              v.ID,
		"resourceId":      v.ResourceId,
		"name":            v.ResourceName,
		"plateNumber":     v.PlateNumber,
		"brand":           v.Brand,
		"model":           v.Model,
		"year":            v.Year,
		"currentOdometer": v.CurrentOdometer,
		"capacity":        v.Capacity,
		"category":        map[string]any{"id": v.CategoryId, "name": v.CategoryName},
		"status":          string(v.ResourceStatus),
		"photoUrl":        nullStr(v.PhotoUrl),
		"energyType":      string(v.EnergyType),
		"isSpdActive":     spdActive,
		"fixedDriver":     fixedDriverField(v.FixedDriverId, v.FixedDriverName),
	}
}

// fixedDriverField builds the {id, name} object surfaced as vehicle.fixedDriver
// (null bila kendaraan tidak punya supir tetap) - dipakai FE untuk auto-pilih
// supir & menyembunyikan pemilihan supir manual saat kendaraan ini dibooking.
func fixedDriverField(id sql.NullInt32, name sql.NullString) any {
	if !id.Valid {
		return nil
	}
	return map[string]any{"id": id.Int32, "name": name.String}
}

// bookable = hanya yang bisa dipesan (tanpa INACTIVE & MAINTENANCE) — pilihan
// resource saat membuat booking. IN_USE tetap tampil: sedang dipakai hari ini
// bukan berarti tidak bisa dipesan untuk tanggal lain.
// hideInactive: pengguna selain admin tidak melihat kendaraan INACTIVE sama
// sekali (daftar, jumlah, maupun filter status).
func (s *VehicleService) List(ctx context.Context, page, limit int, search *string, categoryID *int32, status *string, bookable, hideInactive bool, sortBy, sortOrder string) ([]map[string]any, int64, error) {
	params := repository.ListVehiclesParams{
		Limit:        int32(limit),
		Offset:       int32((page - 1) * limit),
		SortBy:       sortBy,
		SortOrder:    sortOrder,
		BookableOnly: bookable,
		HideInactive: hideInactive,
	}
	if search != nil {
		params.Search = sql.NullString{String: *search, Valid: true}
	}
	if categoryID != nil {
		params.CategoryID = sql.NullInt32{Int32: *categoryID, Valid: true}
	}
	if status != nil {
		params.Status = repository.NullResourceStatus{
			ResourceStatus: repository.ResourceStatus(*status), Valid: true,
		}
	}

	// Jaring pengaman status kendaraan yang sedang di vendor.
	promoteDueMaintenance(ctx, s.q, s.publish)

	rows, err := s.q.ListVehicles(ctx, params)
	if err != nil {
		return nil, 0, err
	}
	total, _ := s.q.CountVehicles(ctx, repository.CountVehiclesParams{
		Search: params.Search, CategoryID: params.CategoryID, Status: params.Status, BookableOnly: bookable,
		HideInactive: hideInactive,
	})

	spdIDs, _ := s.q.GetVehicleIDsWithActiveSpd(ctx)
	spdSet := make(map[int32]bool, len(spdIDs))
	for _, id := range spdIDs {
		spdSet[id] = true
	}

	out := make([]map[string]any, len(rows))
	for i, r := range rows {
		out[i] = serializeVehicleRow(r, spdSet[r.ID])
	}
	s.attachOwnership(ctx, out...)
	return out, total, nil
}

// GetByIDFor: seperti GetByID, tetapi kendaraan INACTIVE disembunyikan (404)
// dari pengguna selain admin.
func (s *VehicleService) GetByIDFor(ctx context.Context, id int32, role string) (map[string]any, error) {
	if role != "ADMIN" {
		v, err := s.q.GetVehicleByID(ctx, id)
		if err != nil || v.ResourceStatus == repository.ResourceStatusINACTIVE {
			return nil, util.ErrNotFound
		}
	}
	return s.GetByID(ctx, id)
}

func (s *VehicleService) GetByID(ctx context.Context, id int32) (map[string]any, error) {
	promoteDueMaintenance(ctx, s.q, s.publish)
	v, err := s.q.GetVehicleByID(ctx, id)
	if err != nil {
		return nil, util.ErrNotFound
	}
	spdIDs, _ := s.q.GetVehicleIDsWithActiveSpd(ctx)
	spdActive := false
	for _, sid := range spdIDs {
		if sid == v.ID {
			spdActive = true
			break
		}
	}
	out := serializeVehicleByID(v, spdActive)
	s.attachOwnership(ctx, out)
	return out, nil
}

func (s *VehicleService) Create(ctx context.Context, req CreateVehicleRequest, actor AuditActor) (map[string]any, error) {
	if _, err := s.q.GetVehicleByPlate(ctx, req.PlateNumber); err == nil {
		return nil, util.NewError(409, "plate number already exists", util.ErrDuplicate)
	}
	own, ownVendor, contract, hasOwn, err := s.resolveOwnership(ctx, req.VehicleOwnershipInput)
	if err != nil {
		return nil, err
	}

	r, err := s.q.CreateResource(ctx, repository.CreateResourceParams{
		Name: req.Name, Type: repository.ResourceTypeVEHICLE,
	})
	if err != nil {
		return nil, err
	}

	energyType := req.EnergyType
	if energyType == "" {
		energyType = string(repository.EnergyTypeBBM)
	}
	_, err = s.q.CreateVehicle(ctx, repository.CreateVehicleParams{
		ResourceId: r.ID, PlateNumber: req.PlateNumber, Brand: req.Brand,
		Model: req.Model, Year: req.Year, CurrentOdometer: req.CurrentOdometer,
		CategoryId: req.CategoryID, Capacity: req.Capacity,
		EnergyType: repository.EnergyType(energyType),
	})
	if err != nil {
		return nil, err
	}

	v, _ := s.q.GetVehicleByPlate(ctx, req.PlateNumber)
	if hasOwn {
		if err := s.q.SetVehicleOwnership(ctx, v.ID, own, ownVendor, contract); err != nil {
			return nil, err
		}
	}
	logAudit(ctx, s.q, actor, "CREATE", "Vehicle", v.ID,
		"Membuat kendaraan "+req.Name+" ("+req.PlateNumber+")")
	return s.GetByID(ctx, v.ID)
}

func (s *VehicleService) Update(ctx context.Context, id int32, req UpdateVehicleRequest, actor AuditActor) (map[string]any, error) {
	v, err := s.q.GetVehicleByID(ctx, id)
	if err != nil {
		return nil, util.ErrNotFound
	}
	// Odometer kendaraan harus data faktual yang monoton naik - satu-satunya
	// jalan menurunkannya adalah kesalahan input, jadi tolak eksplisit di
	// sini (bukan diam-diam di-clamp) supaya adminnya tahu ada yang salah.
	if req.CurrentOdometer < v.CurrentOdometer {
		return nil, util.NewError(400,
			fmt.Sprintf("odometer tidak boleh kurang dari catatan saat ini (%d km) - untuk menurunkan, gunakan Koreksi Odometer", v.CurrentOdometer),
			util.ErrBadRequest)
	}
	own, ownVendor, contract, hasOwn, err := s.resolveOwnership(ctx, req.VehicleOwnershipInput)
	if err != nil {
		return nil, err
	}

	_ = s.q.UpdateResourceName(ctx, repository.UpdateResourceNameParams{
		ID: v.ResourceId, Name: req.Name,
	})
	energyType := repository.EnergyType(req.EnergyType)
	if req.EnergyType == "" {
		energyType = v.EnergyType
	}
	_, err = s.q.UpdateVehicle(ctx, repository.UpdateVehicleParams{
		ID: id, PlateNumber: req.PlateNumber, Brand: req.Brand,
		Model: req.Model, Year: req.Year, CurrentOdometer: req.CurrentOdometer,
		CategoryId: req.CategoryID, Capacity: req.Capacity,
		EnergyType: energyType,
	})
	if err != nil {
		return nil, err
	}
	if hasOwn {
		if err := s.q.SetVehicleOwnership(ctx, id, own, ownVendor, contract); err != nil {
			return nil, err
		}
	}
	logAudit(ctx, s.q, actor, "UPDATE", "Vehicle", id,
		"Mengubah data kendaraan "+req.Name+" ("+req.PlateNumber+")")

	return s.GetByID(ctx, id)
}

// OdometerFloor: angka terendah yang boleh dipakai koreksi odometer [id].
func (s *VehicleService) OdometerFloor(ctx context.Context, id int32) (map[string]any, error) {
	v, err := s.q.GetVehicleByID(ctx, id)
	if err != nil {
		return nil, util.ErrNotFound
	}
	floor, err := s.q.VehicleOdometerFloor(ctx, id)
	if err != nil {
		return nil, err
	}
	return map[string]any{"currentOdometer": v.CurrentOdometer, "minOdometer": floor}, nil
}

// CorrectOdometer mengoreksi odometer kendaraan — boleh naik atau turun.
//
// Turun di bawah bacaan sah yang sudah tercatat (BBM, voucher, trip,
// maintenance, buku saldo) juga boleh (keputusan pemilik produk 2026-11-22:
// mis. setelah pembersihan data uji, atau odometer dicek fisik di pool).
// Supaya hak BBM berikutnya tidak dihitung dari jarak negatif, koreksi turun
// sekaligus memindahkan titik hitung: odometer awal BBM & odometer servis
// terakhir dipotong ke angka baru, dan buku saldo mendapat baris ADJUSTMENT
// (hak 0, keluar 0 → saldo TIDAK berubah) dengan odometer baru sebagai titik
// hitung. Semua dalam satu transaksi.
func (s *VehicleService) CorrectOdometer(ctx context.Context, id int32, req CorrectOdometerRequest, actor AuditActor) (map[string]any, error) {
	v, err := s.q.GetVehicleByID(ctx, id)
	if err != nil {
		return nil, util.ErrNotFound
	}
	reason := strings.TrimSpace(req.Reason)
	if len([]rune(reason)) < 3 {
		return nil, util.NewError(400, "alasan koreksi wajib diisi", util.ErrBadRequest)
	}
	if req.Odometer == v.CurrentOdometer {
		return nil, util.NewError(400, "odometer sama dengan catatan saat ini", util.ErrBadRequest)
	}
	floor, err := s.q.VehicleOdometerFloor(ctx, id)
	if err != nil {
		return nil, err
	}
	if req.Odometer < 0 {
		return nil, util.NewError(400, "odometer tidak boleh negatif", util.ErrBadRequest)
	}
	note := ""
	if req.Odometer < floor {
		if err := s.lowerOdometerBelowReadings(ctx, id, req.Odometer, actor, reason); err != nil {
			return nil, err
		}
		note = fmt.Sprintf(" (di bawah bacaan terakhir %d km - titik hitung saldo BBM dipindah)", floor)
	} else if err := s.q.SetVehicleOdometerExact(ctx, id, req.Odometer); err != nil {
		return nil, err
	}
	logAudit(ctx, s.q, actor, "UPDATE", "Vehicle", id,
		fmt.Sprintf("Koreksi odometer %s (%s): %d → %d km%s. Alasan: %s",
			v.ResourceName, v.PlateNumber, v.CurrentOdometer, req.Odometer, note, reason))
	return s.GetByID(ctx, id)
}

// lowerOdometerBelowReadings: koreksi odometer TURUN di bawah bacaan sah.
// Lihat CorrectOdometer.
func (s *VehicleService) lowerOdometerBelowReadings(ctx context.Context, id, odometer int32, actor AuditActor, reason string) error {
	if s.db == nil {
		return errors.New("koreksi odometer turun membutuhkan koneksi database")
	}
	return withTx(ctx, s.db, func(q *repository.Queries) error {
		p, err := q.LockVehicleFuelProfile(ctx, id)
		if err != nil {
			return util.ErrNotFound
		}
		if err := q.SetVehicleOdometerExact(ctx, id, odometer); err != nil {
			return err
		}
		if err := q.LowerVehicleOdometerRefs(ctx, id, odometer); err != nil {
			return err
		}
		zero := 0.0
		for _, energy := range energiesFor(p.EnergyType) {
			cp, err := q.GetLastFuelCheckpoint(ctx, id, energy)
			if err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					continue
				}
				return err
			}
			if !cp.Odometer.Valid || cp.Odometer.Int32 <= odometer {
				continue
			}
			if _, err := appendLedger(ctx, q, p, energy, ledgerEvent{
				EntryType:   ledgerAdjustment,
				Odometer:    sql.NullInt32{Int32: odometer, Valid: true},
				Accrued:     &zero,
				CreatedByID: actor.UserID,
				Note: fmt.Sprintf("Koreksi odometer turun %d → %d km (titik hitung dipindah, saldo tetap). Alasan: %s",
					cp.Odometer.Int32, odometer, reason),
			}); err != nil {
				return err
			}
		}
		return nil
	})
}

func (s *VehicleService) UpdateStatus(ctx context.Context, id int32, status string, actor AuditActor) (map[string]any, error) {
	v, err := s.q.GetVehicleByID(ctx, id)
	if err != nil {
		return nil, util.ErrNotFound
	}
	if err := guardManualStatusChange(ctx, s.q, v.ResourceId, repository.ResourceStatus(status)); err != nil {
		return nil, err
	}
	_, err = s.q.UpdateResourceStatus(ctx, repository.UpdateResourceStatusParams{
		ID: v.ResourceId, Status: repository.ResourceStatus(status),
	})
	if err != nil {
		return nil, err
	}
	logAudit(ctx, s.q, actor, "UPDATE_STATUS", "Vehicle", id,
		"Mengubah status kendaraan "+v.PlateNumber+" menjadi "+status)
	return s.GetByID(ctx, id)
}

func (s *VehicleService) Delete(ctx context.Context, id int32, actor AuditActor) error {
	v, err := s.q.GetVehicleByID(ctx, id)
	if err != nil {
		return util.ErrNotFound
	}
	if err := s.q.DeleteResource(ctx, v.ResourceId); err != nil {
		return inUseError(err, "kendaraan ini masih punya riwayat (booking, BBM, maintenance, dll) dan tidak bisa dihapus - ubah statusnya jadi INACTIVE saja")
	}
	logAudit(ctx, s.q, actor, "DELETE", "Vehicle", id,
		"Menghapus kendaraan "+v.PlateNumber)
	return nil
}

func (s *VehicleService) UpdatePhoto(ctx context.Context, id int32, photoURL string) (map[string]any, error) {
	_, err := s.q.UpdateVehiclePhoto(ctx, repository.UpdateVehiclePhotoParams{
		ID:       id,
		PhotoUrl: sql.NullString{String: photoURL, Valid: true},
	})
	if err != nil {
		return nil, err
	}
	return s.GetByID(ctx, id)
}

// SetFixedDriver assigns (driverID != nil) or clears (driverID == nil) this
// vehicle's permanent driver pairing. Assigning first releases whatever
// vehicle currently holds that driver as fixed - the DB UNIQUE constraint
// only allows one vehicle per driver, so without this the second UPDATE
// would just fail instead of "moving" the pairing like an admin expects.
func (s *VehicleService) SetFixedDriver(ctx context.Context, id int32, driverID *int32) (map[string]any, error) {
	if _, err := s.q.GetVehicleByID(ctx, id); err != nil {
		return nil, util.ErrNotFound
	}
	var newDriver sql.NullInt32
	if driverID != nil {
		if _, err := s.q.GetDriverByID(ctx, *driverID); err != nil {
			return nil, util.NewError(404, "driver not found", util.ErrNotFound)
		}
		_ = s.q.ClearVehicleFixedDriverByDriver(ctx, *driverID)
		newDriver = sql.NullInt32{Int32: *driverID, Valid: true}
	}
	if _, err := s.q.SetVehicleFixedDriver(ctx, repository.SetVehicleFixedDriverParams{
		VehicleID: id, DriverID: newDriver,
	}); err != nil {
		return nil, err
	}
	return s.GetByID(ctx, id)
}

func (s *VehicleService) ListCategories(ctx context.Context) (any, error) {
	return s.q.ListVehicleCategories(ctx)
}

func (s *VehicleService) CreateCategory(ctx context.Context, name string) (any, error) {
	return s.q.CreateVehicleCategory(ctx, name)
}

func (s *VehicleService) DeleteCategory(ctx context.Context, id int32) error {
	if _, err := s.q.GetVehicleCategoryByID(ctx, id); err != nil {
		return util.ErrNotFound
	}
	return inUseError(s.q.DeleteVehicleCategory(ctx, id),
		"kategori ini masih dipakai kendaraan dan tidak bisa dihapus")
}
