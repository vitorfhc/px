package main

import (
	"database/sql"
	"fmt"
)

// uiCurl is the page's "Copy as cURL": px curl ID --direct, with no proxy
// like a browser's devtools copy, so it repeats the request as px recorded
// it rather than as the page shows it decoded. px ui writes nothing, so a body
// that can't go inline is piped from px body instead of saved to exports/.
func uiCurl(db *sql.DB, tg *target, r *row) string {
	c := *r // curlCmd may read the row again
	pipe := fmt.Sprintf("px -t %s body %d --req --raw", shq(tg.name), r.id)
	cmd, _, err := curlCmdFrom(db, tg.dir, &c, "", "", pipe)
	if err != nil {
		return fmt.Sprintf("# px ui could not build the command (%v): px -t %s curl %d --direct", err, tg.name, r.id)
	}
	return cmd
}
