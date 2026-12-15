// Package rootsql holds the SQL fragments that read a local root's mount
// state as seen by one node. It has no dependencies so the catalogue can
// filter on node availability without importing localmedia.
package rootsql

// NodeJoin joins observations to local_roots (aliased r) by primary key.
// The query binds the current node ID, or an empty string on standalone.
const NodeJoin = ` LEFT JOIN local_node_roots nr
	ON nr.root_id=r.id AND nr.node_id=? AND nr.path=r.path`

// Online uses pre-upgrade state until this node reports on the mount.
const Online = `COALESCE(nr.online, r.online)`
