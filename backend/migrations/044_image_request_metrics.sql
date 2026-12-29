ALTER TABLE gateway_request_metrics
    ADD COLUMN requested_image_size TEXT NOT NULL DEFAULT '',
    ADD COLUMN requested_image_quality TEXT NOT NULL DEFAULT '',
    ADD COLUMN output_image_size TEXT NOT NULL DEFAULT '',
    ADD COLUMN output_image_quality TEXT NOT NULL DEFAULT '';
