package state

// ViewerWatchLeftJoin returns the SQL LEFT JOIN clause and bind argument for a
// viewer's state_watch row keyed on keyExpr.
func (s *State) ViewerWatchLeftJoin(alias, keyExpr string, viewerID int64) (string, any) {
	return "LEFT JOIN state_watch " + alias + " ON " + alias + ".user_id=? AND " + alias + ".rating_key=" + keyExpr, viewerID
}
