package http

import (
	"fmt"
	"log"
	"mime/multipart"
	"strconv"
	"strings"
	"time"

	"booking-system-api/internal/middleware"
	"booking-system-api/internal/service"
	"booking-system-api/internal/util"

	"github.com/gofiber/fiber/v2"
)

// uploadErrorID: alasan penolakan file (util.CheckUpload) dalam bahasa Indonesia.
func uploadErrorID(err error) string {
	msg := err.Error()
	switch {
	case strings.Contains(msg, "size exceeds"):
		return "ukuran file melebihi batas (" + strings.TrimPrefix(msg, "file size exceeds ") + ")"
	case strings.Contains(msg, "type not allowed"):
		return "format harus JPG, PNG, WEBP, atau GIF"
	default:
		return msg
	}
}

// formInt32Ptr parses an optional int32 form value (nil jika kosong/invalid).
func formInt32Ptr(c *fiber.Ctx, key string) *int32 {
	s := c.FormValue(key)
	if s == "" {
		return nil
	}
	v, err := strconv.Atoi(s)
	if err != nil {
		return nil
	}
	n := int32(v)
	return &n
}

type BookingHandler struct {
	svc       *service.BookingService
	attachSvc *service.AttachmentService
}

func NewBookingHandler(svc *service.BookingService, attachSvc *service.AttachmentService) *BookingHandler {
	return &BookingHandler{svc: svc, attachSvc: attachSvc}
}

func (h *BookingHandler) Register(r fiber.Router) {
	auth := middleware.Auth()
	admin := middleware.RequireRole("ADMIN")
	// Booking hanya dibuat oleh ADMIN atau EMPLOYEE - DRIVER menjalankan
	// booking (bukan membuatnya), ROOM_KEEPER cuma checkin/checkout ruangan.
	adminOrEmployee := middleware.RequireRole("ADMIN", "EMPLOYEE")
	// EMPLOYEE included so the booking owner can self-serve start/complete on
	// room bookings; scoped to room + ownership inside Start()/Complete().
	adminOrDriver := middleware.RequireRole("ADMIN", "DRIVER", "ROOM_KEEPER", "EMPLOYEE")
	adminOrRoomKeeper := middleware.RequireRole("ADMIN", "ROOM_KEEPER", "EMPLOYEE")

	g := r.Group("/bookings", auth)
	g.Get("", h.List)
	g.Get("/pending-driver-ratings", h.GetPendingDriverRatings)
	// Perjalanan yang diikuti sebagai penumpang (harus sebelum /:id).
	g.Get("/as-passenger", h.PassengerTrips)
	g.Get("/drivers/:driver_id/ratings", admin, h.GetDriverRatings)
	// Kumpulan rating penjaga ruangan: admin saja (sama seperti supir) - nilai
	// rating hanya boleh dilihat admin & pemberinya.
	g.Get("/room-keepers/:room_keeper_id/ratings", admin, h.GetRoomRatings)
	// Riwayat booking (admin) + ekspor Excel - harus sebelum /:id.
	g.Get("/history", admin, h.History)
	g.Get("/history/export", admin, h.ExportHistory)
	g.Get("/:id", h.GetByID)
	g.Post("", adminOrEmployee, h.Create)
	// Pembuat booking hanya ADMIN/EMPLOYEE; kepemilikan dicek di Cancel().
	g.Patch("/:id/cancel", adminOrEmployee, h.Cancel)
	g.Post("/:id/approve", admin, h.Approve)
	g.Post("/:id/reject", admin, h.Reject)
	g.Patch("/:id/substitute-resource", admin, h.SubstituteResource)
	g.Post("/:id/assign-vehicle", admin, h.AssignVehicle)
	// Pilihan dropdown Tugaskan / Alihkan: supir & kendaraan + pasangan tetap +
	// ketersediaan untuk jadwal booking ini.
	g.Get("/:id/assign-options", admin, h.AssignOptions)
	g.Patch("/:id/start", adminOrDriver, h.Start)
	g.Patch("/:id/complete", adminOrRoomKeeper, h.Complete)
	g.Post("/:id/merge", admin, h.MergeBooking)
	g.Get("/:id/merge-info", auth, h.MergeInfo)
	g.Post("/:id/rate-driver", h.RateDriver)
	g.Get("/:id/driver-rating", auth, h.GetBookingDriverRating)
	g.Post("/:id/rate-room", h.RateRoom)
	g.Get("/:id/room-rating", auth, h.GetBookingRoomRating)
	g.Get("/:id/room-ratings", auth, h.GetBookingRoomRatings)
	g.Get("/:id/approval-log", admin, h.ApprovalLog)
	g.Get("/:id/activity", auth, h.Activity)
	g.Put("/:id/passengers", h.SetPassengers)
	g.Get("/:id/attachments", h.ListAttachments)
	g.Post("/:id/attachments", h.UploadAttachment)
	g.Post("/:id/return-report", middleware.RequireRole("DRIVER"), h.SubmitReturnReport)
	g.Get("/:id/return-report", h.GetReturnReport)
}

func (h *BookingHandler) List(c *fiber.Ctx) error {
	page := queryInt(c, "page", 1)
	limit := queryInt(c, "limit", 20)

	var startFrom, endTo *time.Time
	if s := c.Query("startDate"); s != "" {
		if t, err := time.Parse(time.RFC3339, s); err == nil {
			startFrom = &t
		}
	}
	if e := c.Query("endDate"); e != "" {
		if t, err := time.Parse(time.RFC3339, e); err == nil {
			endTo = &t
		}
	}

	data, total, err := h.svc.List(c.Context(), page, limit,
		queryInt32(c, "userId"), queryString(c, "status"),
		queryInt32(c, "resourceId"), queryString(c, "resourceType"),
		queryInt32(c, "driverId"), startFrom, endTo,
		middleware.GetUserID(c), middleware.GetUserRole(c),
		queryString(c, "search"),
		c.Query("sortBy"), c.Query("sortOrder"),
	)
	if err != nil {
		return err
	}
	return util.Paginated(c, "Bookings retrieved", data, total, page, limit)
}

func (h *BookingHandler) GetByID(c *fiber.Ctx) error {
	id, err := parseID(c, "id")
	if err != nil {
		return err
	}
	data, err := h.svc.GetByID(c.Context(), id, middleware.GetUserID(c), middleware.GetUserRole(c))
	if err != nil {
		return err
	}
	return util.OK(c, "Booking retrieved", data)
}

func (h *BookingHandler) Create(c *fiber.Ctx) error {
	var req service.CreateBookingRequest
	if err := bindAndValidate(c, &req); err != nil {
		return err
	}
	data, err := h.svc.Create(c.Context(), req, auditActor(c))
	if err != nil {
		return err
	}
	return util.Created(c, "Booking created", data)
}

func (h *BookingHandler) Cancel(c *fiber.Ctx) error {
	id, err := parseID(c, "id")
	if err != nil {
		return err
	}
	// Body opsional: aplikasi mobile lama membatalkan tanpa body.
	var req service.CancelBookingRequest
	_ = c.BodyParser(&req)
	data, err := h.svc.Cancel(c.Context(), id, req, auditActor(c), middleware.GetUserRole(c))
	if err != nil {
		return err
	}
	return util.OK(c, "Booking cancelled", data)
}

func (h *BookingHandler) Approve(c *fiber.Ctx) error {
	id, err := parseID(c, "id")
	if err != nil {
		return err
	}
	var req service.ApproveBookingRequest
	_ = c.BodyParser(&req)
	resp, err := h.svc.Approve(c.Context(), id, req, auditActor(c))
	if err != nil {
		return err
	}
	if resp.Warning != "" {
		return c.Status(fiber.StatusOK).JSON(fiber.Map{
			"status":  "success",
			"message": "Booking approved with warning",
			"warning": resp.Warning,
			"data":    resp.Data,
		})
	}
	return util.OK(c, "Booking approved", resp.Data)
}

func (h *BookingHandler) Reject(c *fiber.Ctx) error {
	id, err := parseID(c, "id")
	if err != nil {
		return err
	}
	var req service.RejectBookingRequest
	if err := bindAndValidate(c, &req); err != nil {
		return err
	}
	data, err := h.svc.Reject(c.Context(), id, req, auditActor(c))
	if err != nil {
		return err
	}
	return util.OK(c, "Booking rejected", data)
}

func (h *BookingHandler) SubstituteResource(c *fiber.Ctx) error {
	id, err := parseID(c, "id")
	if err != nil {
		return err
	}
	var req service.SubstituteResourceRequest
	if err := bindAndValidate(c, &req); err != nil {
		return err
	}
	data, err := h.svc.SubstituteResource(c.Context(), id, req, auditActor(c))
	if err != nil {
		return err
	}
	return util.OK(c, "Resource substituted", data)
}

func (h *BookingHandler) AssignVehicle(c *fiber.Ctx) error {
	id, err := parseID(c, "id")
	if err != nil {
		return err
	}
	var req service.AssignVehicleRequest
	if err := bindAndValidate(c, &req); err != nil {
		return err
	}
	data, err := h.svc.AssignVehicle(c.Context(), id, req, auditActor(c))
	if err != nil {
		return err
	}
	return util.OK(c, "Vehicle assigned", data)
}

func (h *BookingHandler) AssignOptions(c *fiber.Ctx) error {
	id, err := parseID(c, "id")
	if err != nil {
		return err
	}
	data, err := h.svc.AssignOptions(c.Context(), id)
	if err != nil {
		return err
	}
	return util.OK(c, "Assign options retrieved", data)
}

func (h *BookingHandler) Start(c *fiber.Ctx) error {
	id, err := parseID(c, "id")
	if err != nil {
		return err
	}
	// Odometer awal + lokasi + foto (multipart). Opsional — hanya untuk kendaraan.
	odometer := formInt32Ptr(c, "odometerStart")
	location := c.FormValue("startLocation")
	var photoURL string
	if file, ferr := c.FormFile("startPhoto"); ferr == nil && file != nil {
		fp, serr := util.SaveUploadedFile(file, "trip_start")
		if serr != nil {
			return serr
		}
		photoURL = "/uploads/" + fp
	}

	data, err := h.svc.Start(c.Context(), id, odometer, location, photoURL,
		auditActor(c), middleware.GetUserRole(c))
	if err != nil {
		return err
	}
	return util.OK(c, "Booking started", data)
}

func (h *BookingHandler) Complete(c *fiber.Ctx) error {
	id, err := parseID(c, "id")
	if err != nil {
		return err
	}
	data, err := h.svc.Complete(c.Context(), id, auditActor(c), middleware.GetUserRole(c))
	if err != nil {
		return err
	}
	return util.OK(c, "Booking completed", data)
}

func (h *BookingHandler) MergeBooking(c *fiber.Ctx) error {
	id, err := parseID(c, "id")
	if err != nil {
		return err
	}
	var req service.MergeBookingRequest
	if err := bindAndValidate(c, &req); err != nil {
		return err
	}
	data, err := h.svc.MergeBookings(c.Context(), id, req, auditActor(c))
	if err != nil {
		return err
	}
	return util.Created(c, "Bookings merged", data)
}

func (h *BookingHandler) MergeInfo(c *fiber.Ctx) error {
	id, err := parseID(c, "id")
	if err != nil {
		return err
	}
	data, err := h.svc.GetMergeInfo(c.Context(), id, middleware.GetUserID(c), middleware.GetUserRole(c))
	if err != nil {
		return err
	}
	return util.OK(c, "Merge info retrieved", data)
}

func (h *BookingHandler) RateDriver(c *fiber.Ctx) error {
	id, err := parseID(c, "id")
	if err != nil {
		return err
	}
	var req service.RateDriverRequest
	if err := bindAndValidate(c, &req); err != nil {
		return err
	}
	data, err := h.svc.RateDriver(c.Context(), id, req, auditActor(c))
	if err != nil {
		return err
	}
	return util.Created(c, "Driver rated", data)
}

// GetPendingDriverRatings lists the current user's COMPLETED vehicle bookings
// that still need a driver rating - drives the reminder modal shown on login.
func (h *BookingHandler) GetPendingDriverRatings(c *fiber.Ctx) error {
	data, err := h.svc.GetPendingDriverRatings(c.Context(), int32(middleware.GetUserID(c)))
	if err != nil {
		return err
	}
	return util.OK(c, "Pending driver ratings retrieved", data)
}

func (h *BookingHandler) GetDriverRatings(c *fiber.Ctx) error {
	id, err := parseID(c, "driver_id")
	if err != nil {
		return err
	}
	data, err := h.svc.GetDriverRatings(c.Context(), id)
	if err != nil {
		return err
	}
	return util.OK(c, "Driver ratings retrieved", data)
}

// GetBookingDriverRating returns the driver rating for a single booking (or 404 if
// the booking has not been rated yet). Used by the FE to decide whether to show the
// rating prompt or the already-submitted rating.
func (h *BookingHandler) GetBookingDriverRating(c *fiber.Ctx) error {
	id, err := parseID(c, "id")
	if err != nil {
		return err
	}
	data, err := h.svc.GetBookingDriverRating(c.Context(), id, int32(middleware.GetUserID(c)), middleware.GetUserRole(c))
	if err != nil {
		return err
	}
	return util.OK(c, "Booking rating retrieved", data)
}

func (h *BookingHandler) RateRoom(c *fiber.Ctx) error {
	id, err := parseID(c, "id")
	if err != nil {
		return err
	}
	var req service.RateRoomRequest
	if err := bindAndValidate(c, &req); err != nil {
		return err
	}
	data, err := h.svc.RateRoom(c.Context(), id, req, auditActor(c))
	if err != nil {
		return err
	}
	return util.Created(c, "Room rated", data)
}

// GetBookingRoomRatings: penjaga ruangan booking ini + rating masing-masing.
func (h *BookingHandler) GetBookingRoomRatings(c *fiber.Ctx) error {
	id, err := parseID(c, "id")
	if err != nil {
		return err
	}
	data, err := h.svc.GetBookingRoomRatings(c.Context(), id, int32(middleware.GetUserID(c)), middleware.GetUserRole(c))
	if err != nil {
		return err
	}
	return util.OK(c, "Booking room ratings retrieved", data)
}

func (h *BookingHandler) GetRoomRatings(c *fiber.Ctx) error {
	id, err := parseID(c, "room_keeper_id")
	if err != nil {
		return err
	}
	data, err := h.svc.GetRoomRatings(c.Context(), id)
	if err != nil {
		return err
	}
	return util.OK(c, "Room ratings retrieved", data)
}

// GetBookingRoomRating returns the room rating for a single booking (or 404 if the
// booking has not been rated yet) - mirrors GetBookingDriverRating.
func (h *BookingHandler) GetBookingRoomRating(c *fiber.Ctx) error {
	id, err := parseID(c, "id")
	if err != nil {
		return err
	}
	data, err := h.svc.GetBookingRoomRating(c.Context(), id, int32(middleware.GetUserID(c)), middleware.GetUserRole(c))
	if err != nil {
		return err
	}
	return util.OK(c, "Booking rating retrieved", data)
}

func (h *BookingHandler) ApprovalLog(c *fiber.Ctx) error {
	id, err := parseID(c, "id")
	if err != nil {
		return err
	}
	data, err := h.svc.GetApprovalLog(c.Context(), id)
	if err != nil {
		return err
	}
	return util.OK(c, "Approval log retrieved", data)
}

func (h *BookingHandler) Activity(c *fiber.Ctx) error {
	id, err := parseID(c, "id")
	if err != nil {
		return err
	}
	data, err := h.svc.GetActivity(c.Context(), id, middleware.GetUserID(c), middleware.GetUserRole(c))
	if err != nil {
		return err
	}
	return util.OK(c, "Activity log retrieved", data)
}

func (h *BookingHandler) ListAttachments(c *fiber.Ctx) error {
	id, err := parseID(c, "id")
	if err != nil {
		return err
	}
	data, err := h.attachSvc.ListByBooking(c.Context(), id)
	if err != nil {
		return err
	}
	return util.OK(c, "Attachments retrieved", data)
}

func (h *BookingHandler) UploadAttachment(c *fiber.Ctx) error {
	id, err := parseID(c, "id")
	if err != nil {
		return err
	}
	fh, err := c.FormFile("file")
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "file is required")
	}
	desc := c.FormValue("description")
	uploaderID := int32(middleware.GetUserID(c))
	data, err := h.attachSvc.UploadForBooking(c.Context(), id, uploaderID, middleware.GetUserRole(c), fh, desc)
	if err != nil {
		return err
	}
	return util.Created(c, "Attachment uploaded", data)
}

func (h *BookingHandler) SubmitReturnReport(c *fiber.Ctx) error {
	id, err := parseID(c, "id")
	if err != nil {
		return err
	}

	note := c.FormValue("note")
	location := c.FormValue("location")
	if note == "" {
		return fiber.NewError(fiber.StatusBadRequest, "note is required")
	}
	if location == "" {
		return fiber.NewError(fiber.StatusBadRequest, "location is required")
	}

	odometer := formInt32Ptr(c, "odometer")
	uploaderID := int32(middleware.GetUserID(c))

	// Foto diperiksa SEBELUM laporan disimpan: dulu foto yang terlalu besar /
	// formatnya tidak didukung dibuang diam-diam setelah laporan masuk, jadi
	// perjalanan tercatat "tanpa foto" padahal pengirim sudah melampirkannya.
	var photos []*multipart.FileHeader
	if form, ferr := c.MultipartForm(); ferr == nil {
		photos = append(photos, form.File["photos[]"]...)
		photos = append(photos, form.File["photo"]...) // nama field lama (satu foto)
	}
	for i, fh := range photos {
		if cerr := util.CheckUpload(fh); cerr != nil {
			return fiber.NewError(fiber.StatusBadRequest,
				fmt.Sprintf("foto ke-%d (%s) tidak bisa diunggah: %s", i+1, fh.Filename, uploadErrorID(cerr)))
		}
	}

	if err = h.svc.SubmitReturnReport(c.Context(), id, note, location, odometer, auditActor(c)); err != nil {
		return err
	}

	uploadedPhotos := make([]map[string]any, 0, len(photos))
	for _, fh := range photos {
		p, pErr := h.attachSvc.UploadReturnPhoto(c.Context(), id, uploaderID, fh)
		if pErr != nil {
			// Sudah lolos CheckUpload - sisa kemungkinan: gagal tulis disk/DB.
			log.Printf("return report #%d: foto %q gagal disimpan: %v", id, fh.Filename, pErr)
			continue
		}
		uploadedPhotos = append(uploadedPhotos, p)
	}

	return util.Created(c, "Return report submitted", map[string]any{
		"bookingId": id,
		"note":      note,
		"location":  location,
		"photos":    uploadedPhotos,
	})
}

func (h *BookingHandler) GetReturnReport(c *fiber.Ctx) error {
	id, err := parseID(c, "id")
	if err != nil {
		return err
	}
	data, err := h.svc.GetReturnReport(c.Context(), id, middleware.GetUserID(c), middleware.GetUserRole(c))
	if err != nil {
		return err
	}
	return util.OK(c, "Return report retrieved", data)
}

// SetPassengers: ganti daftar karyawan yang ikut (pemesan / admin).
func (h *BookingHandler) SetPassengers(c *fiber.Ctx) error {
	id, err := parseID(c, "id")
	if err != nil {
		return err
	}
	var req service.SetPassengersRequest
	if err := c.BodyParser(&req); err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid request body")
	}
	data, err := h.svc.SetPassengers(c.Context(), id, req, auditActor(c), middleware.GetUserRole(c))
	if err != nil {
		return err
	}
	return util.OK(c, "Passengers updated", data)
}

// PassengerTrips: perjalanan yang diikuti user (bukan pemesannya).
func (h *BookingHandler) PassengerTrips(c *fiber.Ctx) error {
	data, err := h.svc.PassengerTrips(c.Context(), int32(middleware.GetUserID(c)))
	if err != nil {
		return err
	}
	return util.OK(c, "Passenger trips", data)
}
