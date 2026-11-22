-- Nilai rating hanya boleh dilihat admin & pemberi rating. Notifikasi
-- "Penilaian diterima" (memuat jumlah bintang) yang dulu dikirim ke supir dan
-- penjaga ruangan dihapus; backend sudah tidak membuatnya lagi, jadi DELETE
-- ini aman dijalankan ulang di setiap deploy.
DELETE FROM notifications WHERE type IN ('DRIVER_RATED', 'ROOM_KEEPER_RATED');
