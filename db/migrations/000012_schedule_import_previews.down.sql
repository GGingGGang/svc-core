DROP TABLE IF EXISTS schedule_import_previews;
DROP TABLE IF EXISTS schedule_import_file_hashes;
UPDATE schedules SET source='manual' WHERE source='ics';
ALTER TABLE schedules MODIFY COLUMN source ENUM('manual','ai') NOT NULL DEFAULT 'manual';
