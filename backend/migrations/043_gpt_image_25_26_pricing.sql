-- Sub2API v0.2.33 lists the same token rates for these six image model IDs.
-- Preserve the published per-image rates, multipliers and administrator edits.
WITH additions AS (
    SELECT jsonb_build_object('model', name) || $price$
    {
      "standard": {
        "input": 5000000,
        "output": 0,
        "cache_read": 1250000,
        "cache_write": 0,
        "image_input": 8000000,
        "image_output": 30000000
      },
      "long_context_tokens": 0,
      "long_input_bps": 10000,
      "long_output_bps": 10000
    }
    $price$::jsonb AS model
    FROM (VALUES
        ('gpt-image-2.5-flare'),
        ('gpt-image-2.5-flare-2026-09-08'),
        ('gpt-image-2.5-sunburst'),
        ('gpt-image-2.5-sunburst-2026-09-08'),
        ('gpt-image-2.6-flare'),
        ('gpt-image-2.6-sunburst')
    ) AS models(name)
), current_version AS (
    SELECT p.id, p.config
    FROM current_pricing c JOIN pricing_versions p ON p.id = c.version_id
    WHERE c.singleton
    FOR UPDATE OF c
), missing AS (
    SELECT jsonb_agg(a.model ORDER BY a.model->>'model') AS models
    FROM additions a, current_version v
    WHERE NOT EXISTS (
        SELECT 1 FROM jsonb_array_elements(v.config->'models') existing
        WHERE existing->>'model' = a.model->>'model'
    )
), published AS (
    INSERT INTO pricing_versions(published_by, reason, config)
    SELECT 'system', '补充 GPT Image 2.5 和 2.6 模型价格，保留现有价格和倍率',
           jsonb_set(v.config, '{models}', v.config->'models' || m.models)
    FROM current_version v, missing m
    WHERE m.models IS NOT NULL
    RETURNING id
)
UPDATE current_pricing SET version_id = published.id FROM published WHERE singleton;
