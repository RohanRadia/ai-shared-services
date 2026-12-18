-- Round 108 / Architect r107 option (c): read-time person-merge alias closure.
-- Acceptance criteria: Security Reviewer SA-RPT-108 r108-c (AC1-AC7).
--
-- An MS-00a merge moves identities from a WhatsApp-only person onto a contacts
-- person and writes person_merges. With MergeDocMoveLimit = 0 (r107c) every
-- merge with documents is phone_match_docs_deferred: the older documents keep
-- the source person_id and are never rewritten (a person_id UPDATE is a
-- non-HOT update that rewrites the HNSW and GIN entries of every row).
-- Instead, every read that filters or reports by person resolves the merge
-- ledger at read time, so a read returns exactly what it would return had
-- every document been moved along each open merge, in merge order.
--
-- Definitions (only open edges count: undone_at IS NULL; an undone merge is
-- ignored, so an unmerge shrinks the closure and no document row changes).
--
--   The canonical edge of x: of x's open outgoing merges, the one with the
--     earliest created_at, then the smallest id. tryMerge locks the source's
--     identities FOR UPDATE and moves all of them, so a second concurrent merge
--     of the same source finds no identity and is refused; two open outgoing
--     edges are not expected, but if they exist this rule resolves them.
--   person_merge_path(p): the walk p, x1, x2, ... along canonical edges,
--     each person once. It stops at a person with no open outgoing merge (the
--     root) or just before revisiting a person (a cycle). More than 32 edges
--     RAISE 'person_merge_path: merge chain exceeds depth 32' (fail closed:
--     never a truncated, wrong answer). NULL in, NULL out.
--   person_merge_canonical(p): the last person of the path when it is a root.
--     When the walk closed a cycle, the cycle members are the path from the
--     revisited person to the end, and canonical is the into_person of the
--     earliest-created (then smallest-id) canonical edge among them. Every
--     member of a cycle, and every person whose walk enters it, therefore has
--     the same canonical person. NULL in, NULL out.
--   person_merge_aliases(p): { x reachable backwards from p over canonical
--     edges : person_merge_canonical(x) = p }. So it is empty when p is merged
--     away, contains p when p is canonical, and every person x is in exactly
--     one alias set, aliases(canonical(x)). Backward depth above 32 RAISEs
--     like the path; more than 512 people RAISE 'person_merge_aliases: alias
--     set exceeds cap'. The recursive scan is cut at cap + 1 rows, so neither
--     a long chain nor a wide set is ever enumerated without bound. NULL in,
--     empty out.
--
-- Snapshot (AC2): the functions are STABLE, so every statement inside them
-- reads with the snapshot of the calling query. Readers call them inside the
-- same SQL statement as the document read: the ledger and the documents are
-- read in one snapshot, and an unmerge that commits is seen by the next
-- statement (READ COMMITTED) with no cache anywhere. Nothing in Go keeps an
-- alias set across statements.
--
-- The reference model assumes a document on a source person predates its
-- merge: after a merge the identities sit on the target, so a new document
-- resolves to the target and is never stamped on the source.
--
-- The functions read person_merges only and return ids only. They are
-- SECURITY DEFINER, owned by context_migrator (which already has SELECT on
-- person_merges, 020), because context_mcp has no privilege on the ledger and
-- gets none. No table, role, secret, metadata key or Terraform.
--
-- NEW INDEXES (planner support for both walk directions over open edges)
--   person_merges_open_from_idx (from_person, created_at, id) WHERE undone_at IS NULL
--   person_merges_open_into_idx (into_person) WHERE undone_at IS NULL
--
-- NEW GRANTS (every one in this file; EXECUTE only, no table privilege)
--   context_mcp       : EXECUTE person_merge_canonical(uuid), person_merge_aliases(uuid)
--                       (search, list_recent, get_thread, get_document)
--   context_processor : EXECUTE both (reads documents)
--   context_retention : EXECUTE both, and person_merge_path(uuid) (purge: a
--                       person or merge about to be erased first re-homes the
--                       deferred documents that resolve through it, so their
--                       person matches the moved world instead of the FK's
--                       ON DELETE SET NULL; legal-hold reads)
--   context_owner     : EXECUTE both (owner reads)
-- PUBLIC has no EXECUTE.
--
-- PARALLEL SAFE: the functions only read person_merges. Left unmarked, a
-- plpgsql call makes the whole read parallel-unsafe (bench: +115 ms on an
-- unfiltered hybrid search over 291k documents).

CREATE INDEX person_merges_open_from_idx ON person_merges (from_person, created_at, id) WHERE undone_at IS NULL;
CREATE INDEX person_merges_open_into_idx ON person_merges (into_person) WHERE undone_at IS NULL;

CREATE FUNCTION person_merge_path(p uuid) RETURNS uuid[]
LANGUAGE plpgsql STABLE PARALLEL SAFE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
DECLARE
  walk uuid[];
  cur  uuid := p;
  nxt  uuid;
BEGIN
  IF p IS NULL THEN
    RETURN NULL;
  END IF;
  walk := ARRAY[p];
  LOOP
    SELECT m.into_person INTO nxt
    FROM person_merges m
    WHERE m.from_person = cur AND m.undone_at IS NULL
    ORDER BY m.created_at, m.id
    LIMIT 1;
    IF NOT FOUND OR nxt = ANY (walk) THEN
      RETURN walk;
    END IF;
    IF cardinality(walk) > 32 THEN
      RAISE EXCEPTION 'person_merge_path: merge chain exceeds depth 32'
        USING ERRCODE = 'program_limit_exceeded';
    END IF;
    walk := walk || nxt;
    cur := nxt;
  END LOOP;
END
$$;

CREATE FUNCTION person_merge_canonical(p uuid) RETURNS uuid
LANGUAGE plpgsql STABLE PARALLEL SAFE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
DECLARE
  walk  uuid[];
  tail  uuid;
  nxt   uuid;
  canon uuid;
BEGIN
  IF p IS NULL THEN
    RETURN NULL;
  END IF;
  walk := person_merge_path(p);
  tail := walk[cardinality(walk)];
  SELECT m.into_person INTO nxt
  FROM person_merges m
  WHERE m.from_person = tail AND m.undone_at IS NULL
  ORDER BY m.created_at, m.id
  LIMIT 1;
  IF NOT FOUND THEN
    RETURN tail; -- a root
  END IF;
  -- The walk closed a cycle at nxt: members are walk[pos(nxt)..]. Canonical
  -- is the into_person of the earliest canonical edge inside the cycle.
  SELECT e.into_person INTO canon
  FROM unnest(walk[array_position(walk, nxt):cardinality(walk)]) AS c(x)
  CROSS JOIN LATERAL (
    SELECT m.into_person, m.created_at, m.id
    FROM person_merges m
    WHERE m.from_person = c.x AND m.undone_at IS NULL
    ORDER BY m.created_at, m.id
    LIMIT 1
  ) e
  ORDER BY e.created_at, e.id
  LIMIT 1;
  RETURN canon;
END
$$;

CREATE FUNCTION person_merge_aliases(p uuid) RETURNS uuid[]
LANGUAGE plpgsql STABLE PARALLEL SAFE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
DECLARE
  reach    uuid[];
  deepest  integer;
  res      uuid[];
BEGIN
  IF p IS NULL THEN
    RETURN '{}'::uuid[];
  END IF;
  -- Backwards over canonical edges only (each person has at most one, so this
  -- is a tree walk and each person is reached once; the path check stops a
  -- cycle coming back round). Depth 33 is generated only to detect overflow,
  -- and the scan stops after cap + 1 rows.
  WITH RECURSIVE up(person, depth, path) AS (
    SELECT p, 0, ARRAY[p]
    UNION ALL
    SELECT m.from_person, u.depth + 1, u.path || m.from_person
    FROM up u
    JOIN person_merges m ON m.into_person = u.person AND m.undone_at IS NULL
    WHERE u.depth < 33
      AND NOT m.from_person = ANY (u.path)
      AND m.id = (SELECT m2.id FROM person_merges m2
                  WHERE m2.from_person = m.from_person AND m2.undone_at IS NULL
                  ORDER BY m2.created_at, m2.id
                  LIMIT 1)
  )
  SELECT array_agg(s.person), max(s.depth) INTO reach, deepest
  FROM (SELECT person, depth FROM up LIMIT 513) s;
  IF cardinality(reach) > 512 THEN
    RAISE EXCEPTION 'person_merge_aliases: alias set exceeds cap'
      USING ERRCODE = 'program_limit_exceeded';
  END IF;
  IF deepest > 32 THEN
    RAISE EXCEPTION 'person_merge_aliases: merge chain exceeds depth 32'
      USING ERRCODE = 'program_limit_exceeded';
  END IF;
  SELECT COALESCE(array_agg(DISTINCT x), '{}'::uuid[]) INTO res
  FROM unnest(reach) AS r(x)
  WHERE person_merge_canonical(x) = p;
  RETURN res;
END
$$;

REVOKE ALL ON FUNCTION person_merge_path(uuid) FROM PUBLIC;
REVOKE ALL ON FUNCTION person_merge_canonical(uuid) FROM PUBLIC;
REVOKE ALL ON FUNCTION person_merge_aliases(uuid) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION person_merge_path(uuid) TO context_retention;
GRANT EXECUTE ON FUNCTION person_merge_canonical(uuid) TO context_mcp, context_processor, context_retention, context_owner;
GRANT EXECUTE ON FUNCTION person_merge_aliases(uuid) TO context_mcp, context_processor, context_retention, context_owner;
ALTER FUNCTION person_merge_path(uuid) OWNER TO context_migrator;
ALTER FUNCTION person_merge_canonical(uuid) OWNER TO context_migrator;
ALTER FUNCTION person_merge_aliases(uuid) OWNER TO context_migrator;
