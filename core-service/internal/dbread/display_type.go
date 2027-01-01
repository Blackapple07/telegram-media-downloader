package dbread

import "strings"

// DisplayTypeSQL preserves the Telegram kind in storage. Only animations
// with a recognized suffix change buckets in the library and preview jobs.
// Both downloads and peer_downloads have these columns.
const DisplayTypeSQL = `(CASE WHEN d.file_type='gif' THEN
    CASE lower(substr(coalesce(nullif(d.file_name,''),d.file_path),-4))
        WHEN '.mp4' THEN 'video'
        WHEN '.gif' THEN 'photo'
        ELSE d.file_type END
    ELSE d.file_type END)`

// Single-table queries without the d alias.
var SingleDisplayTypeSQL = strings.ReplaceAll(DisplayTypeSQL, "d.", "")
