-- Create "benchmark_telemetry" table
CREATE TABLE `benchmark_telemetry` (
  `benchmark_id` text NOT NULL,
  `seq` integer NOT NULL,
  `timestamp_ms` integer NOT NULL,
  `phase` text NOT NULL DEFAULT '',
  `trial_name` text NOT NULL DEFAULT '',
  `payload` blob NOT NULL,
  PRIMARY KEY (`benchmark_id`, `seq`),
  CONSTRAINT `0` FOREIGN KEY (`benchmark_id`) REFERENCES `benchmarks` (`id`) ON UPDATE NO ACTION ON DELETE CASCADE
);
-- Create index "benchmark_telemetry_by_bench" to table: "benchmark_telemetry"
CREATE INDEX `benchmark_telemetry_by_bench` ON `benchmark_telemetry` (`benchmark_id`, `phase`, `seq`);
