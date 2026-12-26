package postgres

// zoneNodeSQL is true when the layout node n.node represents a zone. Saving and
// deleting both use it, so their order does not matter.
//
// The clients write a zone as {id, position: {x, y}, data, size}, where id is the
// zone's id and data is empty or holds rowOffsets. A node with another type,
// another key or another shape is something else and is stored as sent, even
// when its id looks like a zone's. The CASEs keep the jsonb operators away from
// values they reject.
const zoneNodeSQL = `CASE WHEN jsonb_typeof(n.node) = 'object'
	         AND jsonb_typeof(COALESCE(n.node->'data', '{}'::jsonb)) = 'object'
	    THEN COALESCE(
	             jsonb_typeof(n.node->'id') = 'string'
	         AND n.node->>'id' ~* '^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$'
	         AND COALESCE(n.node->>'type', 'sectionNode') = 'sectionNode'
	         AND jsonb_typeof(n.node->'position'->'x') = 'number'
	         AND jsonb_typeof(n.node->'position'->'y') = 'number'
	         AND n.node - '{id,type,position,data,size}'::text[] = '{}'::jsonb
	         AND COALESCE(n.node->'data', '{}'::jsonb) - 'rowOffsets' = '{}'::jsonb,
	         false)
	    ELSE false END`
