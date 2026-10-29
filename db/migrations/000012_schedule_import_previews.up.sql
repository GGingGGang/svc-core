ALTER TABLE schedules MODIFY COLUMN source ENUM('manual','ai','ics') NOT NULL DEFAULT 'manual';

CREATE TABLE schedule_import_previews (
  preview_id BINARY(16) NOT NULL,
  user_id BINARY(16) NOT NULL,
  file_hash BINARY(32) NOT NULL,
  items_json JSON NOT NULL,
  expires_at DATETIME(3) NOT NULL,
  PRIMARY KEY (preview_id),
  KEY idx_import_preview_user_hash (user_id, file_hash),
  KEY idx_import_preview_expiry (expires_at)
) ENGINE=InnoDB;

CREATE TABLE schedule_import_file_hashes (
  user_id BINARY(16) NOT NULL,
  file_hash BINARY(32) NOT NULL,
  expires_at DATETIME(3) NOT NULL,
  PRIMARY KEY (user_id, file_hash),
  KEY idx_import_file_hash_expiry (expires_at)
) ENGINE=InnoDB;
