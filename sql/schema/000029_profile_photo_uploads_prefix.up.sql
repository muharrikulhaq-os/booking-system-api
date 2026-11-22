-- Foto profil dulu tersimpan sebagai path mentah "profile/2026/11/x.jpg"
-- (tanpa "/uploads/"), sehingga web & mobile membentuk URL gambar yang salah
-- dan foto tidak pernah tampil. Sekarang backend menyimpan "/uploads/...";
-- baris lama dirapikan di sini. Aman dijalankan ulang (hanya menyentuh baris
-- yang belum berawalan "/uploads/", "/files/", atau "http").
UPDATE users
SET "profilePhoto" = '/uploads/' || ltrim("profilePhoto", '/')
WHERE "profilePhoto" IS NOT NULL
  AND btrim("profilePhoto") <> ''
  AND "profilePhoto" NOT LIKE '/uploads/%'
  AND "profilePhoto" NOT LIKE '/files/%'
  AND "profilePhoto" NOT LIKE 'http%';
