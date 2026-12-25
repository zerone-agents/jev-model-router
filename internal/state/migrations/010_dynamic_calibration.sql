CREATE TABLE calibration_states(
 id TEXT PRIMARY KEY,
 payload BLOB NOT NULL,
 modified_ns INTEGER NOT NULL
);
CREATE TABLE calibration_samples(
 id TEXT PRIMARY KEY REFERENCES calibration_states(id) ON DELETE CASCADE,
 payload BLOB NOT NULL
);
ALTER TABLE config_meta ADD COLUMN calibration_epoch INTEGER NOT NULL DEFAULT 1;
