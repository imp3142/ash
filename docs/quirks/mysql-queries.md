# MySQL query-related quirks for ASH rules

Researched from the MySQL Reference Manual (8.0 pages fetched in full or in part; 8.4 'what changed' page; 5.7 pages mostly unreachable by the fetch tool, so 5.7 statements are tagged accordingly). Each entry says what the quirk is, which versions it touches, how to spot it in pt-stalk, PMM, error-log and slow-log data, and the source page. Where a detail (default value, error text, state name) was not on the page read and comes from general knowledge it is marked as such; verify before hard-coding. Detection regexes are PCRE-style suggestions to be written generically (not tied to a ticket).

Entries: 58. Same data as JSON: `mysql-queries.json`.


## DDL and metadata locks

### `ddl_mdl_pileup`

- **Summary:** An ALTER (or other DDL) needs an exclusive metadata lock briefly at its start and again at commit. If any earlier transaction holds a shared MDL on the table (even an idle one that only ran a SELECT), the DDL queues, and every later statement on that table queues behind the pending DDL, so one idle transaction stalls the whole table.
- **Versions:** 5.7, 8.0, 8.4 (same; 8.0.13+ also keeps MDL of XA PREPARED transactions across disconnect/restart)
- **Detection:** Processlist State = 'Waiting for table metadata lock' (regex ^Waiting for (table|schema|global read|event|stored (function|procedure)|trigger) metadata lock$ ; also generic ^Waiting for .* lock$). Pattern: one DDL thread (Info ~ (?i)^\s*(alter|drop|rename|truncate|create\s+index|optimize|analyze)) in that state plus N>=2 DML threads on the same table in the same state, plus exactly one Command=Sleep thread with a large Time (the holder) that also appears in InnoDB status TRANSACTIONS as ACTIVE with no current query. Features: count of threads in the state, max Time in the state, age of the oldest open trx. lock_wait_timeout in SHOW VARIABLES (default 31536000 s, i.e. effectively no timeout: from general knowledge, the MDL page did not state it). Threads_running climbs while QPS drops.
- **Severity:** Table-wide stall; connection pile-up up to max_connections; Threads_running spike
- **Source:** https://dev.mysql.com/doc/refman/8.0/en/innodb-online-ddl-performance.html (Online DDL and Metadata Locks) ; https://dev.mysql.com/doc/refman/8.0/en/metadata-locking.html (Metadata Locking)

### `ddl_copy_algorithm_blocks_dml`

- **Summary:** Operations that cannot run INPLACE or INSTANT fall back to ALGORITHM=COPY, which rebuilds the table into a temporary copy and does not allow concurrent DML. Typical COPY-only cases: changing a column data type, dropping a primary key (unless combined with adding one), adding/reordering a STORED generated column, CONVERT TO CHARACTER SET, adding a foreign key with foreign_key_checks=1, toggling file-per-table encryption.
- **Versions:** 5.7, 8.0, 8.4 (list differs slightly per version)
- **Detection:** Processlist State on the ALTER thread = 'copy to tmp table' (lowercase; distinct from the SELECT state 'Copying to tmp table') with Info matching (?i)^\s*alter\s+table and a large Time; concurrent writers in 'Waiting for table metadata lock'. Info regex for risky forms: (?i)modify\s+(column\s+)?\w+\s+\w+ , change\s+column, convert\s+to\s+(character\s+set|charset), drop\s+primary\s+key. Slow log: Query_time huge with Rows_affected equal to table row count (nonzero rows affected = table was rebuilt). Disk: iostat write burst, datadir free space drops by table size.
- **Severity:** Writes blocked for the duration; replica lag afterwards (the ALTER replays serially on replicas)
- **Source:** https://dev.mysql.com/doc/refman/8.0/en/innodb-online-ddl-operations.html (Online DDL Support for Column/Primary Key/Generated Column/Foreign Key Operations)

### `ddl_instant_algorithm_versions`

- **Summary:** ADD COLUMN is INSTANT only from 8.0.12 (last position only until 8.0.29), RENAME COLUMN INSTANT from 8.0.28, DROP COLUMN INSTANT from 8.0.29; INSTANT is the default only from those versions. 5.7 has no INSTANT at all, so ADD COLUMN there is an INPLACE table rebuild. A table can accumulate at most 64 instant row versions; after that the next instant change fails until a rebuild.
- **Versions:** 5.7 none; 8.0.12 add; 8.0.28 rename; 8.0.29 drop and add-anywhere; 8.4 same as late 8.0
- **Detection:** A long-running ALTER ... ADD/DROP COLUMN in the slow log or processlist on a version where it should be instant (Version variable >= 8.0.29) implies it was not instant (explicit ALGORITHM=INPLACE/COPY, instant version limit reached, or other clauses combined in the same ALTER). Rule needs version from SHOW GLOBAL VARIABLES (version) and Info regex (?i)add\s+column|drop\s+column. Otherwise not detectable.
- **Severity:** Unexpected table rebuild instead of metadata-only change
- **Source:** https://dev.mysql.com/doc/refman/8.0/en/innodb-online-ddl-operations.html (Version Differences / instant column notes; Column Operations)

### `ddl_online_log_too_big`

- **Summary:** An online (LOCK=NONE) INPLACE operation records concurrent DML in a temporary log. If that log exceeds innodb_online_alter_log_max_size, the DDL fails with DB_ONLINE_LOG_TOO_BIG and rolls back after possibly hours of work. Also fails at the end when concurrent DML violates the new definition (duplicate keys for a new UNIQUE index, NULLs for a new PRIMARY KEY).
- **Versions:** 5.6+, 5.7, 8.0, 8.4
- **Detection:** Client/slow-log error 1799 with text like "Creating index '...' required more than 'innodb_online_alter_log_max_size' bytes of modification log. Please try again." (wording from error reference/general knowledge; the failure-conditions page names only DB_ONLINE_LOG_TOO_BIG). Pre-signal: ALTER thread with large Time while Com_insert+Com_update+Com_delete rate is high and innodb_online_alter_log_max_size (variable; default 128 MiB per general knowledge) is small. Slow log entry for the ALTER with Rows_affected 0 and long Query_time.
- **Severity:** Wasted hours of ALTER work, IO and temp-space burn, then failure
- **Source:** https://dev.mysql.com/doc/refman/8.0/en/innodb-online-ddl-failure-conditions.html (Online DDL Failure Conditions)

### `ddl_tmpdir_full`

- **Summary:** Index creation and rebuilds write temporary sort files to tmpdir (or innodb_tmpdir); if that filesystem fills up the ALTER fails, and a rebuild also needs free space in the datadir for the new table copy.
- **Versions:** 5.7, 8.0, 8.4
- **Detection:** Error log lines about 'No space left on device' / 'errno: 28' near an ALTER; df/free-space series of tmpdir/datadir hitting 0 during an ALTER (pt-stalk df output, node_filesystem_avail_bytes in PMM). Processlist ALTER thread State 'altering table' or 'copy to tmp table'.
- **Severity:** Failed DDL, possibly a full disk affecting the whole server
- **Source:** https://dev.mysql.com/doc/refman/8.0/en/innodb-online-ddl-failure-conditions.html (Online DDL Failure Conditions)

### `ddl_fk_cascade_wait`

- **Summary:** ALTER TABLE on a table involved in foreign keys can wait on transactions that trigger CASCADE or SET NULL actions on it, even if the altered columns are unrelated, and updating a parent table takes MDL on the child as well.
- **Versions:** 5.7, 8.0, 8.4
- **Detection:** Same signal as ddl_mdl_pileup, but the lock holder is a transaction touching a related (child or parent) table, not the altered table itself. Correlate by FK graph, which is not in the captures; so treat as 'MDL wait with no visible holder on the same table'.
- **Severity:** Unexpected DDL blocking
- **Source:** https://dev.mysql.com/doc/refman/8.0/en/innodb-online-ddl-operations.html (Foreign Key Operations note) ; https://dev.mysql.com/doc/refman/8.0/en/metadata-locking.html

### `optimize_table_full_rebuild`

- **Summary:** For InnoDB, OPTIMIZE TABLE is mapped to ALTER TABLE ... FORCE plus ANALYZE (online rebuild); it falls back to table COPY with FULLTEXT indexes or old_alter_table=ON. It is written to the binary log by default so replicas rebuild too.
- **Versions:** 5.6.17+ online rebuild; 5.7, 8.0, 8.4
- **Detection:** Processlist Info regex (?i)^\s*optimize\s+(no_write_to_binlog\s+|local\s+)?table with large Time; disk and iostat write burst; replica lag afterwards. Error-log/client message "Table does not support optimize, doing recreate + analyze instead" is normal, not an error.
- **Severity:** Long IO-heavy rebuild, MDL waits at start/end, replica lag
- **Source:** https://dev.mysql.com/doc/refman/8.0/en/optimize-table.html (OPTIMIZE TABLE) ; https://dev.mysql.com/doc/refman/8.0/en/innodb-online-ddl-operations.html

### `analyze_table_flush_lock`

- **Summary:** Before 8.0.24, ANALYZE TABLE needed a flush lock: a long query already using the table blocked it, and every later statement on the table then waited behind the ANALYZE ('Waiting for table flush'). 8.0.24+ no longer makes later statements wait. 5.7 has the old behaviour. InnoDB also auto-recalculates stats in background, so manual ANALYZE is often unnecessary.
- **Versions:** 5.7 and 8.0 < 8.0.24 affected; fixed 8.0.24; 8.4 not affected
- **Detection:** State = 'Waiting for table flush' (and Info ~ (?i)^\s*(analyze|flush)\s+(no_write_to_binlog\s+|local\s+)?table) with several other threads on the same table in the same state while one long SELECT runs. Check version < 8.0.24.
- **Severity:** Table-wide stall behind one slow query
- **Source:** https://dev.mysql.com/doc/refman/8.0/en/analyze-table.html (ANALYZE TABLE, Key Distribution Analysis)

### `truncate_drop_ahi_scan`

- **Summary:** In 5.7 and earlier TRUNCATE TABLE (and DROP TABLE) with a large buffer pool and adaptive hash index enabled triggered an LRU scan to remove hash entries and could stall the server (Bug #68184). In 8.0 TRUNCATE is remapped to DROP + CREATE and avoids that scan. The DROP TABLE and AHI/buffer-pool page do not document the scan for DROP itself.
- **Versions:** 5.7 and earlier affected for TRUNCATE; 8.0 fixed for TRUNCATE; DROP TABLE: not documented in the pages read
- **Detection:** Info regex (?i)^\s*(truncate|drop)\s+table with unusually long Time, followed by many threads in 'Waiting for table metadata lock' and, in InnoDB status SEMAPHORES, waits on rw-latches created in btr0sea.c. Variables: innodb_adaptive_hash_index=ON, large innodb_buffer_pool_size, version 5.7. Not detectable more precisely from these sources.
- **Severity:** Server-wide stall seconds to minutes on big pools
- **Source:** https://dev.mysql.com/doc/refman/8.0/en/truncate-table.html (TRUNCATE TABLE, Performance Considerations) ; https://dev.mysql.com/doc/refman/8.0/en/drop-table.html

### `truncate_implicit_commit_fk`

- **Summary:** TRUNCATE TABLE is DDL: it commits implicitly, cannot be rolled back (atomic in 8.0), resets AUTO_INCREMENT, does not fire ON DELETE triggers, fails when other tables reference it by foreign key, and cannot run while the session holds LOCK TABLES. It is always logged as a statement.
- **Versions:** 5.7, 8.0, 8.4
- **Detection:** Info regex (?i)^\s*truncate\s+(table\s+)?\S+ ; error log/client 'Cannot truncate a table referenced in a foreign key constraint'. Mostly informational; flag when TRUNCATE appears inside a session that holds an open transaction.
- **Severity:** Surprise data loss, implicit commit, MDL wait
- **Source:** https://dev.mysql.com/doc/refman/8.0/en/truncate-table.html (TRUNCATE TABLE)

### `rename_table_mdl_queue`

- **Summary:** RENAME TABLE takes exclusive MDL; the manual's own example shows a queued RENAME ahead of an INSERT, redirecting the INSERT to the renamed table. Pending exclusive requests outrank readers, so a blocked RENAME (used by pt-online-schema-change/gh-ost cutover) stalls traffic like any other DDL.
- **Versions:** 5.7, 8.0, 8.4
- **Detection:** Info regex (?i)^\s*rename\s+table ; State 'Waiting for table metadata lock' on the RENAME and on following statements; typical during online-schema-change cut-over (table names _t_new, _t_old, _gho/_ghc).
- **Severity:** Short but sharp stall at cut-over
- **Source:** https://dev.mysql.com/doc/refman/8.0/en/metadata-locking.html (Metadata Lock Acquisition)

### `add_index_variants`

- **Summary:** Adding a plain secondary index is INPLACE and permits DML, but adding the first FULLTEXT index may rebuild the table and blocks DML, and SPATIAL indexes use LOCK=SHARED (DML blocked); sorting spills to tmpdir.
- **Versions:** 5.7, 8.0, 8.4 (FULLTEXT/SPATIAL online restrictions unchanged)
- **Detection:** Info regex (?i)(add|create)\s+(fulltext|spatial)\s+(index|key) with writers piling up in 'Waiting for table metadata lock'. Plain (?i)create\s+index/add\s+index: only elapsed Time and IO.
- **Severity:** Write stall for FULLTEXT/SPATIAL; IO load otherwise
- **Source:** https://dev.mysql.com/doc/refman/8.0/en/innodb-online-ddl-operations.html (Index Operations)

### `mdl_xa_prepared`

- **Summary:** From 8.0.13 the MDL of a transaction in XA PREPARED state survives client disconnect and server restart until XA COMMIT/ROLLBACK, so DDL can wait on a lock held by no live session.
- **Versions:** 8.0.13+, 8.4
- **Detection:** State 'Waiting for table metadata lock' with no matching Sleep thread holding it; InnoDB status TRANSACTIONS may list a PREPARED transaction; error log may mention prepared transactions recovered at startup. Info/trx text 'XA'.
- **Severity:** Unexplained DDL hang after crash/restart
- **Source:** https://dev.mysql.com/doc/refman/8.0/en/metadata-locking.html (Metadata Lock Acquisition)


## Locking reads and DML

### `rr_gap_next_key_locks`

- **Summary:** Under REPEATABLE READ (default) locking reads, UPDATE and DELETE take next-key locks (record plus gap before it) on every scanned index range, and may lock the gap after the last record, so concurrent INSERTs into the range block even though no existing row conflicts. READ COMMITTED mostly removes gap locks.
- **Versions:** 5.7, 8.0, 8.4 (same)
- **Detection:** InnoDB status TRANSACTIONS/deadlock text: 'lock_mode X locks gap before rec', 'lock_mode X locks gap before rec insert intention waiting', 'lock_mode X waiting' (versus 'locks rec but not gap' = plain record lock). Variable transaction_isolation / tx_isolation = REPEATABLE-READ. Insert statements (Info ^INSERT) in State 'update' / lock-wait while a different trx has few rows changed. Deadlock section pairs of INSERTs and range UPDATE/DELETE/SELECT FOR UPDATE.
- **Severity:** Insert stalls, deadlocks, lock wait timeouts that look unexplained
- **Source:** https://dev.mysql.com/doc/refman/8.0/en/innodb-next-key-locking.html (Phantom Rows) ; https://dev.mysql.com/doc/refman/8.0/en/innodb-locks-set.html (Locks Set by Different SQL Statements)

### `locking_read_held_until_commit`

- **Summary:** SELECT ... FOR UPDATE / FOR SHARE (and LOCK IN SHARE MODE) lock every index entry they scan until COMMIT or ROLLBACK, so with autocommit off or inside START TRANSACTION the locks outlive the statement; rows rejected by WHERE are released early only with a unique-index lookup.
- **Versions:** 5.7, 8.0, 8.4 (FOR SHARE alias from 8.0; privilege relaxed 8.0.22)
- **Detection:** Info regex (?i)\bfor\s+(update|share)\b|lock\s+in\s+share\s+mode ; InnoDB status: trx ACTIVE for long with high 'row lock(s)' count in '<n> lock struct(s), heap size ..., <m> row lock(s)'; other trx 'LOCK WAIT' with 'waiting for this lock to be granted'. Innodb_row_lock_waits and Innodb_row_lock_time_avg counters rising.
- **Severity:** Row-lock waits, lock wait timeout (1205)
- **Source:** https://dev.mysql.com/doc/refman/8.0/en/innodb-locking-reads.html (Locking Reads)

### `nowait_skip_locked`

- **Summary:** NOWAIT fails immediately with error 3572 when a row is locked; SKIP LOCKED silently omits locked rows (inconsistent results, intended for queue tables). Both are flagged unsafe for statement-based replication.
- **Versions:** 8.0.1+, 8.4 (not in 5.7)
- **Detection:** Info regex (?i)\b(nowait|skip\s+locked)\b ; error 3572 text 'Do not wait for lock.' (application side, not normally in these captures); with binlog_format=STATEMENT an unsafe-statement warning (error 1592) in the error log.
- **Severity:** Application-visible errors or missed rows; not a server stall
- **Source:** https://dev.mysql.com/doc/refman/8.0/en/innodb-locking-reads.html (Locking Read Concurrency with NOWAIT and SKIP LOCKED)

### `insert_select_shared_locks`

- **Summary:** INSERT ... SELECT and CREATE TABLE ... SELECT take shared next-key locks on all rows read from the source (so statement-based binlog replay is deterministic) except under READ COMMITTED, where the read is consistent and lock-free; the target gets exclusive record locks.
- **Versions:** 5.7, 8.0, 8.4
- **Detection:** Info regex (?i)^\s*(insert|replace)\s+(ignore\s+)?into\s+.*\bselect\b|create\s+table\s+.*\bselect\b with large Time; other sessions' UPDATE/DELETE on the source table in lock wait; InnoDB status trx with huge 'row lock(s)' count. Also a source=target INSERT ... SELECT creates an internal temp table.
- **Severity:** Source table writes blocked, lock waits, large undo
- **Source:** https://dev.mysql.com/doc/refman/8.0/en/innodb-locks-set.html (INSERT ... SELECT, CREATE TABLE ... SELECT)

### `replace_iodku_locking`

- **Summary:** REPLACE takes an exclusive next-key lock on a colliding row and does delete+insert; INSERT ... ON DUPLICATE KEY UPDATE takes an exclusive (not shared) lock on the duplicate and is unsafe for statement logging on tables with more than one unique key. Concurrent upserts on the same keys are a classic deadlock source.
- **Versions:** 5.7, 8.0, 8.4
- **Detection:** LATEST DETECTED DEADLOCK section whose statements match (?i)^\s*replace\s|on\s+duplicate\s+key\s+update ; lock modes 'X' with 'locks gap before rec' on unique indexes. With binlog_format=STATEMENT: error 1592 warnings.
- **Severity:** Deadlocks and lock waits under concurrent upserts
- **Source:** https://dev.mysql.com/doc/refman/8.0/en/innodb-locks-set.html (REPLACE, INSERT ... ON DUPLICATE KEY UPDATE)

### `dml_without_index_locks_table`

- **Summary:** An UPDATE or DELETE that cannot use an index scans and locks every row it examines, which in effect locks the whole table and blocks all inserts by others. Under REPEATABLE READ rows scanned but not matched stay locked until commit.
- **Versions:** 5.7, 8.0, 8.4
- **Detection:** Slow log: UPDATE/DELETE with Rows_examined >> Rows_affected (Rows_examined approx table rows) and large Lock_time of other statements. InnoDB status: trx with row lock(s) count ~ table size; many 'LOCK WAIT' trx. Info regex (?i)^\s*(update|delete)\b with Time large. sql_safe_updates variable OFF.
- **Severity:** Total write outage on the table; lock wait timeouts
- **Source:** https://dev.mysql.com/doc/refman/8.0/en/innodb-locks-set.html (UPDATE and DELETE locking)

### `autoinc_lock_modes`

- **Summary:** innodb_autoinc_lock_mode 0 and 1 take a table-level AUTO-INC lock (mode 0 for all inserts, mode 1 for bulk inserts like INSERT...SELECT/LOAD DATA) held to end of statement, serialising inserts. Mode 2 (default from 8.0, previously 1) takes none but is unsafe with statement-based replication and leaves gaps.
- **Versions:** 5.7 default 1; 8.0 and 8.4 default 2
- **Detection:** Variable innodb_autoinc_lock_mode (SHOW GLOBAL VARIABLES). InnoDB status lock lines 'TABLE LOCK table ... trx id ... lock mode AUTO-INC waiting' (pattern lock mode AUTO-INC). Many inserts in lock wait during a big INSERT ... SELECT/LOAD DATA. With binlog_format=STATEMENT and mode 2: replica data drift risk.
- **Severity:** Insert serialisation (modes 0/1); replica drift (mode 2 + SBR)
- **Source:** https://dev.mysql.com/doc/refman/8.0/en/innodb-auto-increment-handling.html (AUTO_INCREMENT Handling in InnoDB)

### `innodb_deadlocks_and_lock_timeout`

- **Summary:** InnoDB detects deadlocks, rolls back one victim and records the last one in LATEST DETECTED DEADLOCK; row-lock waits beyond innodb_lock_wait_timeout fail the statement (error 1205), and by default only the statement, not the transaction, is rolled back unless innodb_rollback_on_timeout=ON. innodb_print_all_deadlocks writes every deadlock to the error log.
- **Versions:** 5.7, 8.0, 8.4
- **Detection:** InnoDB status section 'LATEST DETERMINED/DETECTED DEADLOCK' (regex ^LATEST DETECTED DEADLOCK) with '*** WE ROLL BACK TRANSACTION (n)'; error log blocks starting 'InnoDB: Transactions deadlock detected' when innodb_print_all_deadlocks=ON; status counters Innodb_row_lock_waits / Innodb_row_lock_time_avg; error 1205 text 'Lock wait timeout exceeded; try restarting transaction'. Defaults for innodb_lock_wait_timeout (50 s) and rollback_on_timeout (OFF) are from general knowledge (the sysvar page was not fully read).
- **Severity:** Failed transactions, application retries, a stuck trx holding locks (partial rollback leaves it open)
- **Source:** https://dev.mysql.com/doc/refman/8.0/en/innodb-parameters.html (innodb_lock_wait_timeout, innodb_rollback_on_timeout, innodb_print_all_deadlocks) ; https://dev.mysql.com/doc/refman/8.0/en/innodb-locks-set.html


## Long transactions, undo and purge

### `long_trx_history_list`

- **Summary:** InnoDB cannot purge update-undo while any open read view might need it, so a long transaction (even read-only, e.g. mysqldump --single-transaction or a SELECT after autocommit=0 with no COMMIT) makes the history list and undo tablespace grow and later slows reads that must walk old versions.
- **Versions:** 5.7, 8.0, 8.4
- **Detection:** InnoDB status TRANSACTIONS: 'History list length N' (regex History list length (\d+)), trend rising; typical normal is under a few thousand per the manual. Same section: oldest 'ACTIVE N sec' trx. Counter derivative: trx_rseg_history_len from INFORMATION_SCHEMA.INNODB_METRICS, or PMM mysql_info_schema_innodb_metrics_transaction_trx_rseg_history_len. Undo tablespace file size (.ibu in 8.0, undo_00x in 5.7) growing; 'Purge done for trx's n:o <' falling behind 'Trx id counter'.
- **Severity:** Undo bloat, slower queries, disk fill, slow shutdown
- **Source:** https://dev.mysql.com/doc/refman/8.0/en/innodb-purge-configuration.html (Purge Configuration) ; https://dev.mysql.com/doc/refman/8.0/en/innodb-multi-versioning.html (InnoDB Multi-Versioning)

### `idle_in_transaction`

- **Summary:** A session in Command=Sleep with an open transaction holds its row locks, its read view (blocks purge) and its metadata locks (blocks DDL) until COMMIT/ROLLBACK; the manual stresses committing regularly, including read-only transactions.
- **Versions:** 5.7, 8.0, 8.4
- **Detection:** Processlist Command='Sleep' with Time large AND the same thread id appears in InnoDB status TRANSACTIONS as 'ACTIVE n sec' (with 'MySQL thread id X'); or information_schema.innodb_trx.trx_state='RUNNING' with trx_started old and trx_mysql_thread_id matching a Sleep thread. Followers: threads in 'Waiting for table metadata lock' and rising History list length.
- **Severity:** Root cause of MDL pile-ups, lock waits, purge lag
- **Source:** https://dev.mysql.com/doc/refman/8.0/en/metadata-locking.html (locks held until end of transaction) ; https://dev.mysql.com/doc/refman/8.0/en/innodb-multi-versioning.html

### `large_dml_batch_purge_lag`

- **Summary:** A very large DELETE or UPDATE creates a lot of undo and delete-marked records, one huge transaction that is slow to roll back, and a purge backlog. innodb_max_purge_lag (default 0 = off) can throttle DML once the backlog passes a threshold; formula changed in 8.0.14; innodb_purge_threads default 4 (8.4: 1 if <=16 CPUs).
- **Versions:** 5.7, 8.0 (purge delay formula changed 8.0.14; redistribution 8.0.26), 8.4 purge_threads default changed
- **Detection:** Slow log: DELETE/UPDATE with Rows_affected in the millions and Query_time long; Info regex (?i)^\s*delete\s+from\s+\S+\s*(where\s.*)?$ without LIMIT; InnoDB status: trx ACTIVE with large 'undo log entries N' (regex undo log entries (\d+)), rising History list length after it commits; binlog_cache disk spill; replica lag when the big event replays. innodb_max_purge_lag variable = 0.
- **Severity:** Purge lag, replica lag, long rollback if killed, undo growth
- **Source:** https://dev.mysql.com/doc/refman/8.0/en/innodb-purge-configuration.html (innodb_max_purge_lag, innodb_purge_threads) ; https://dev.mysql.com/doc/refman/8.4/en/mysql-nutshell.html (changed defaults)


## Query shapes and thread states

### `internal_tmp_table_disk_spill`

- **Summary:** Internal temporary tables (UNION, derived tables/CTEs, GROUP BY with different ORDER BY, DISTINCT+ORDER BY, GROUP_CONCAT, COUNT(DISTINCT), window functions, semijoin materialization) start in memory and move to an on-disk InnoDB table when they pass tmp_table_size. From 8.0.28 tmp_table_size is per table for TempTable; the engine's own cap is temptable_max_ram (1 GiB; 8.4: 3% of RAM, 1-4 GiB) before overflow to mmap files or InnoDB. Known gap: Created_tmp_disk_tables does not count mmap overflow (default in 8.0).
- **Versions:** 5.7 MEMORY->MyISAM/InnoDB; 8.0.13 TempTable BLOB support; 8.0.16 disk always InnoDB; 8.0.28 tmp_table_size meaning; 8.4 temptable_use_mmap OFF, max_mmap 0
- **Detection:** Status Created_tmp_disk_tables / Created_tmp_tables ratio and derivative (alert at sustained >25% or fast absolute rate); processlist State 'converting HEAP to ondisk' and 'Copying to tmp table on disk'; State 'Creating tmp table', 'removing tmp table'. Variables tmp_table_size, max_heap_table_size, internal_tmp_mem_storage_engine, temptable_max_ram. 8.0 default: disk-spills to mmap are invisible in these counters: also check temptable memory in PMM/top (RES) and (8.4) trust the counter.
- **Severity:** Disk IO, slow queries, tmpdir/datadir space
- **Source:** https://dev.mysql.com/doc/refman/8.0/en/internal-temporary-tables.html (Internal Temporary Table Use in MySQL)

### `filesort_merge_passes`

- **Summary:** A filesort that does not fit in sort_buffer_size spills to temporary files and merges them; Sort_merge_passes counts the merge passes. 8.0.12+ allocates the sort buffer incrementally. 'Creating sort index' is the state for sorts of internal temporary tables, 'Sorting result' for ordinary tables (the manual's wording).
- **Versions:** 5.7, 8.0 (max_length_for_sort_data deprecated 8.0.20), 8.4
- **Detection:** Status Sort_merge_passes derivative (per second, and per Sort_rows); processlist State regex ^(Creating sort index|Sorting result)$ with Time > few seconds; iostat writes to tmpdir; Info regex (?i)order\s+by (no ORDER BY index known without EXPLAIN, so use slow-log Rows_examined >> Rows_sent). Variable sort_buffer_size very large (e.g. >= 64M) is itself a risk.
- **Severity:** CPU/IO bound queries; memory pressure when sort_buffer_size is oversized
- **Source:** https://dev.mysql.com/doc/refman/8.0/en/order-by-optimization.html (ORDER BY Optimization, Filesort) ; https://dev.mysql.com/doc/refman/8.0/en/general-thread-states.html

### `thread_state_sending_data_executing`

- **Summary:** 'Sending data' meant 'reading and processing rows and sending them' and was the longest state of most SELECTs. From 8.0.17 it is folded into 'executing'. Rules must accept both and treat long Time in either as a busy statement (scan/join/lock-free work), not as a network problem.
- **Versions:** 5.7 and 8.0 < 8.0.17: 'Sending data'; 8.0.17+ and 8.4: 'executing'
- **Detection:** Processlist State regex ^(Sending data|executing)$; combine with Time, Info, and slow-log Rows_examined/Rows_sent. A cluster of long-running such threads plus rising CPU and Handler_read_rnd_next = scan-bound workload.
- **Severity:** CPU saturation, long queries
- **Source:** https://dev.mysql.com/doc/refman/8.0/en/general-thread-states.html (Sending data / executing)

### `thread_state_statistics`

- **Summary:** State 'statistics' is the optimizer computing statistics to build a plan; the manual says a long stay can mean the server is disk-bound. With huge IN lists and eq_range_index_dive_limit this is also where index dives are done (inference).
- **Versions:** 5.7, 8.0, 8.4
- **Detection:** State = 'statistics' with Time >= 1-2 s on several threads; correlate with iostat await/util and Info containing IN ( lists of thousands of values.
- **Severity:** Planning cost; disk contention
- **Source:** https://dev.mysql.com/doc/refman/8.0/en/general-thread-states.html (statistics)

### `thread_state_end_phase`

- **Summary:** 'query end' precedes 'freeing items', followed by 'cleaning up'; 'end' is the end of DML/ALTER and may include writing the binary log event; 'closing tables' flushes changed data and the manual says slowness means a full disk or heavy disk use. The docs do not attribute long 'query end'/'freeing items' to commit fsync stalls, but in practice they appear when commit/binlog flush is slow.
- **Versions:** 5.7, 8.0, 8.4 ('end' and 'closing tables' documented in 5.7 and 8.0)
- **Detection:** Processlist State regex ^(query end|freeing items|end|closing tables|cleaning up|logging slow query)$ with Time >= 1 s on multiple threads at once = commit/IO stall rather than a bad query. Correlate with iostat await, Innodb_os_log_fsyncs, binlog sync settings (sync_binlog, innodb_flush_log_at_trx_commit).
- **Severity:** Commit stall, usually disk IO
- **Source:** https://dev.mysql.com/doc/refman/8.0/en/general-thread-states.html (query end, freeing items, end, closing tables)

### `thread_state_system_lock`

- **Summary:** 'System lock' means the thread called mysql_lock_tables() and has not changed state, covering waits for internal or external table locks; the manual calls it a general state with many causes. Mostly MyISAM or system tables; InnoDB rarely sits here long.
- **Versions:** 5.7, 8.0, 8.4
- **Detection:** State = 'System lock' (or 'Locking system tables') with Time > 5 s; list holders: threads with LOCK TABLES, MyISAM writes, FLUSH TABLES.
- **Severity:** Table-lock queueing (MyISAM/system tables)
- **Source:** https://dev.mysql.com/doc/refman/8.0/en/general-thread-states.html (System lock)

### `thread_state_opening_tables`

- **Summary:** 'Opening tables' should be near-instant; long values mean a blocking ALTER TABLE or LOCK TABLES, or table_open_cache too small (thrashing).
- **Versions:** 5.7, 8.0, 8.4
- **Detection:** State = 'Opening tables' / 'Waiting for table flush' with Time > 1 s; status Opened_tables derivative high and Table_open_cache_misses / overflows (8.0) high, Open_tables == table_open_cache.
- **Severity:** Connection stalls, CPU and IO on dictionary lookups
- **Source:** https://dev.mysql.com/doc/refman/8.0/en/general-thread-states.html (Opening tables) ; https://dev.mysql.com/doc/refman/8.0/en/server-status-variables.html (Opened_tables)

### `thread_state_checking_permissions`

- **Summary:** 'checking permissions' is the privilege check phase. The manual says nothing on slow causes; in practice long durations point to contention on the grant tables/dictionary (FLUSH PRIVILEGES, mass GRANT, huge numbers of accounts) or a stalled server (common belief, not from the docs).
- **Versions:** 5.7, 8.0, 8.4
- **Detection:** State = 'checking permissions' with Time > 1 s on many threads simultaneously. Weak signal; correlate with Info ~ (?i)^(grant|revoke|flush privileges|create user).
- **Severity:** Brief global stall
- **Source:** https://dev.mysql.com/doc/refman/8.0/en/general-thread-states.html (checking permissions)

### `thread_state_lock_waits_family`

- **Summary:** Waits appear as 'Waiting for <lock_type> lock': 'Waiting for table metadata lock', 'Waiting for schema metadata lock', 'Waiting for global read lock', 'Waiting for commit lock', 'Waiting for table level lock' (THR_LOCK, MyISAM), 'Waiting for table flush', and event/trigger/stored procedure/function metadata locks. Row-lock waits inside InnoDB are NOT shown by a special state (the thread shows 'updating'/'executing'/'update').
- **Versions:** 5.7, 8.0, 8.4
- **Detection:** Processlist State regex ^Waiting for .+ lock$|^Waiting for table flush$|^Waiting for commit lock$ . Row-lock waits detected only from InnoDB status TRANSACTIONS ('LOCK WAIT', 'lock_mode X ... waiting') or sys.innodb_lock_waits.
- **Severity:** Classification input for any wait pile-up
- **Source:** https://dev.mysql.com/doc/refman/8.0/en/general-thread-states.html (Waiting for lock_type lock)

### `full_scan_signals`

- **Summary:** Table scans and full index scans show in handler counters and in the slow log even without EXPLAIN: Handler_read_rnd_next and Handler_read_first high mean scans; Handler_read_rnd high means sorted/random row reads; Select_scan, Select_full_join and Select_range_check count unindexed plans.
- **Versions:** 5.7, 8.0, 8.4
- **Detection:** Status derivative ratio Handler_read_rnd_next / (Handler_read_key + Handler_read_next + Handler_read_first + Handler_read_rnd_next) > 0.5; Select_full_join/Com_select; Slow log: Rows_examined/Rows_sent > 100 (also Percona '# Full_scan: Yes', 'No_index_used'/'Filesort'/'Tmp_table_on_disk' flags when log_slow_verbosity includes them). Select_* and Sort_* descriptions not visible in the page section I could read.
- **Severity:** CPU/IO saturation; buffer pool churn
- **Source:** https://dev.mysql.com/doc/refman/8.0/en/server-status-variables.html (Handler_read_rnd_next, Handler_read_first, Handler_read_rnd)

### `large_offset_pagination`

- **Summary:** LIMIT offset,count reads and discards offset rows; cost grows with the offset. The manual's LIMIT page does not discuss large offsets at all, so this is not an officially documented quirk.
- **Versions:** 5.7, 8.0, 8.4
- **Detection:** Info regex (?i)\blimit\s+\d{4,}\s*,\s*\d+|\boffset\s+\d{4,} ; slow log Rows_examined approx offset+count while Rows_sent=count.
- **Severity:** Slow pagination scans, CPU
- **Source:** https://dev.mysql.com/doc/refman/8.0/en/limit-optimization.html (LIMIT Query Optimization; offset not covered)

### `implicit_type_conversion`

- **Summary:** Comparing an indexed string column to a number prevents index lookup (many strings convert to the same number); comparing columns of different character sets (utf8mb4 vs latin1) also precludes index use. The collation-conversion detail beyond that page is not in the type-conversion page.
- **Versions:** 5.7, 8.0, 8.4
- **Detection:** Not directly visible. Heuristic: slow log Rows_examined approximately equals table size for single-row equality queries; Info regex (?i)\b\w+\s*=\s*\d+\b on columns known to be strings (needs schema; not in captures), or joins across tables with differing charsets. Mostly 'not detectable from these sources'.
- **Severity:** Full scans from simple lookups
- **Source:** https://dev.mysql.com/doc/refman/8.0/en/type-conversion.html (Type Conversion in Expression Evaluation) ; https://dev.mysql.com/doc/refman/8.0/en/mysql-indexes.html (How MySQL Uses Indexes)

### `order_by_rand`

- **Summary:** RAND() is evaluated per row and cannot be used for index optimisation; ORDER BY RAND() builds a temporary table of all candidate rows with a random key and sorts it. Also unsafe for statement-based replication.
- **Versions:** 5.7, 8.0, 8.4
- **Detection:** Info regex (?i)order\s+by\s+rand\s*\(  ; States 'Creating sort index'/'Copying to tmp table'/'Sorting result'; Created_tmp_tables and possibly Created_tmp_disk_tables rising; slow log Rows_examined = table size, Rows_sent small; error 1592 warnings with binlog_format=STATEMENT.
- **Severity:** CPU, tmp-table churn, full scans
- **Source:** https://dev.mysql.com/doc/refman/8.0/en/mathematical-functions.html (RAND())

### `count_star_innodb`

- **Summary:** InnoDB keeps no row count; SELECT COUNT(*) scans the smallest secondary index (or the clustered index). 8.0.13+ optimised the no-WHERE single-thread case; it remains O(rows) and slow when pages are not in the buffer pool.
- **Versions:** 5.7 slower; 8.0.13+ better for unfiltered case; 8.4 same
- **Detection:** Info regex (?i)^\s*select\s+count\s*\(\s*(\*|1)\s*\)\s+from\s+\S+\s*;?\s*$ with Time long; slow log Rows_examined approx table size, Rows_sent=1.
- **Severity:** Repeated scans; IO on cold pools
- **Source:** https://dev.mysql.com/doc/refman/8.0/en/aggregate-functions.html (COUNT())

### `like_leading_wildcard`

- **Summary:** A LIKE pattern starting with % cannot use a B-tree index range (the manual states LIKE 'prefix%' is a range access but does not discuss the leading-% form on the pages read); AHI docs note leading % queries do not benefit from it.
- **Versions:** 5.7, 8.0, 8.4
- **Detection:** Info regex (?i)\blike\s+(concat\s*\(\s*'%'|['"]%) ; slow log Rows_examined >> Rows_sent. Doc on the leading wildcard itself not found in the pages read.
- **Severity:** Full scans
- **Source:** https://dev.mysql.com/doc/refman/8.0/en/range-optimization.html (LIKE prefix as range) ; https://dev.mysql.com/doc/refman/8.0/en/innodb-adaptive-hash.html

### `limit_without_order_by`

- **Summary:** Without a unique ORDER BY, which rows LIMIT returns depends on the plan, and LIMIT can change the order of ties; replication-wise, UPDATE/DELETE with LIMIT is on the unsafe list for statement logging, so replicas may change different rows. The manual does not say the unsafe flag is specific to missing ORDER BY.
- **Versions:** 5.7, 8.0, 8.4 (prefer_ordering_index switch from 8.0.21)
- **Detection:** Info regex (?i)^\s*(update|delete)\b.*\blimit\s+\d+\s*;?\s*$ without order by ; error log note/warning for error 1592 ('Statement may not be safe to log in statement format' in the error reference; error-log text 'Unsafe statement written to the binary log using statement format since BINLOG_FORMAT = STATEMENT' is from general knowledge). binlog_format = STATEMENT or MIXED in variables.
- **Severity:** Replica data drift under SBR; nondeterministic results
- **Source:** https://dev.mysql.com/doc/refman/8.0/en/limit-optimization.html (LIMIT) ; https://dev.mysql.com/doc/refman/8.0/en/replication-rbr-safe-unsafe.html (Determination of Safe and Unsafe Statements in Binary Logging)

### `unsafe_statement_flood`

- **Summary:** Unsafe-statement warnings (error 1592) are rate-limited in the error log: after more than 50 within 50 seconds, the log shows 'The last warning was repeated N times in last S seconds' instead. Under MIXED the statements silently switch to row format.
- **Versions:** 5.7, 8.0, 8.4
- **Detection:** Error log regex The last warning was repeated (\d+) times in last (\d+) seconds ; or repeated 'Unsafe statement written to the binary log' lines; variable binlog_format.
- **Severity:** Error-log noise, SBR drift risk, row-format bloat under MIXED
- **Source:** https://dev.mysql.com/doc/refman/8.0/en/replication-rbr-safe-unsafe.html

### `subquery_dml_no_semijoin`

- **Summary:** Single-table UPDATE/DELETE with a subquery cannot use semijoin or materialization; the documented workaround is rewriting as a multi-table UPDATE/DELETE with a join. Related: NOT IN (subquery) cannot become a semijoin and NOT IN with NULLs filters rows (general knowledge); derived tables/CTEs are merged or materialized into internal temp tables.
- **Versions:** 5.7 (derived tables merge introduced 5.7), 8.0, 8.4
- **Detection:** Info regex (?i)^\s*(update|delete)\b.*\b(in|exists)\s*\(\s*select ; (?i)\bnot\s+in\s*\(\s*select ; long Time and Rows_examined high in slow log; Created_tmp_tables rising.
- **Severity:** Slow DML, lock footprint grows with scanned rows
- **Source:** https://dev.mysql.com/doc/refman/8.0/en/subquery-optimization.html (Optimizing Subqueries, Derived Tables, View References, and CTEs)


## Replication, backup and global locks

### `ftwrl_global_read_lock`

- **Summary:** FLUSH TABLES WITH READ LOCK closes all tables and takes the global read lock; it first waits for in-flight statements and transactions, and while held (or even while pending) other writers queue. Starting a transaction does not release it; only UNLOCK TABLES does. The manual does not explicitly say it blocks all commits.
- **Versions:** 5.7, 8.0, 8.4
- **Detection:** Info regex (?i)^\s*flush\s+(no_write_to_binlog\s+|local\s+)?tables\s+with\s+read\s+lock ; State on FTWRL = 'Waiting for table flush' or 'Waiting for commit lock'; other threads State 'Waiting for global read lock'; typical culprit: a long SELECT started before FTWRL, or backup tools (mysqldump --master-data, xtrabackup without backup locks).
- **Severity:** Total write stall, connection pile-up
- **Source:** https://dev.mysql.com/doc/refman/8.0/en/flush.html (FLUSH TABLES WITH READ LOCK) ; https://dev.mysql.com/doc/refman/8.0/en/general-thread-states.html

### `flush_tables_waits_long_query`

- **Summary:** A plain FLUSH TABLES (or FLUSH TABLES tbl) waits until all threads close the affected tables, so it stalls behind one slow query and then blocks new statements on those tables ('Waiting for table flush'). FLUSH TABLES ... FOR EXPORT additionally blocks while other transactions that modified those tables are active.
- **Versions:** 5.7, 8.0, 8.4
- **Detection:** State = 'Waiting for table flush' for the FLUSH thread (Info ~ (?i)^\s*flush\s+(no_write_to_binlog\s+|local\s+)?tables?) and for following queries on that table; plus one long-running query holding the table open.
- **Severity:** Table or server-wide stall
- **Source:** https://dev.mysql.com/doc/refman/8.0/en/flush.html (FLUSH TABLES) ; https://dev.mysql.com/doc/refman/8.0/en/general-thread-states.html (Waiting for table flush)

### `lock_tables_blocking`

- **Summary:** LOCK TABLES commits any open transaction, blocks until all requested locks are available, and a WRITE lock excludes all other sessions' access; with autocommit=1 InnoDB takes no internal lock and deadlocks are easy. LOW_PRIORITY WRITE is deprecated in 8.0 and a syntax error in 8.4.
- **Versions:** 5.7, 8.0 (LOW_PRIORITY deprecated), 8.4 (removed)
- **Detection:** Info regex (?i)^\s*lock\s+tables? ; State 'Waiting for table metadata lock' / 'Waiting for table level lock' on the requester and 'Waiting for table metadata lock' behind it; holder shows Command=Sleep with Time large after LOCK TABLES with no UNLOCK TABLES.
- **Severity:** Full-table blocking, backup scripts hanging
- **Source:** https://dev.mysql.com/doc/refman/8.0/en/lock-tables.html (LOCK TABLES and UNLOCK TABLES) ; https://dev.mysql.com/doc/refman/8.4/en/mysql-nutshell.html

### `binlog_cache_spill`

- **Summary:** Transactions bigger than binlog_cache_size (32 KiB) spill their binary-log events to a temp file; max_binlog_cache_size (default effectively unlimited) is the hard cap: exceeding it fails the transaction with 'Multi-statement transaction required more than 'max_binlog_cache_size' bytes of storage'. Large transactions also produce binlog files larger than max_binlog_size.
- **Versions:** 5.7, 8.0, 8.4
- **Detection:** Status ratio Binlog_cache_disk_use / Binlog_cache_use (sustained > 1-5%) and Binlog_stmt_cache_disk_use; error text above in client/error log; variables binlog_cache_size, max_binlog_cache_size; slow-log large Rows_affected.
- **Severity:** Temp-file IO on tmpdir, failed big transactions, replica lag
- **Source:** https://dev.mysql.com/doc/refman/8.0/en/replication-options-binary-log.html (binlog_cache_size, max_binlog_cache_size) ; https://dev.mysql.com/doc/refman/8.0/en/server-status-variables.html (Binlog_cache_disk_use)

### `prepared_stmt_leak`

- **Summary:** Prepared statements are per session and freed at session end; pooled long-lived connections that prepare without closing grow Prepared_stmt_count until max_prepared_stmt_count is hit and new PREPAREs fail (error 1461).
- **Versions:** 5.7, 8.0, 8.4
- **Detection:** Status Prepared_stmt_count approaching max_prepared_stmt_count (default 16382, from general knowledge); derivative of Com_stmt_prepare minus Com_stmt_close persistently positive; error text 'Can't create more than max_prepared_stmt_count statements (current value: N)' in client/app logs; memory growth in top RES.
- **Severity:** Application errors, memory growth
- **Source:** https://dev.mysql.com/doc/refman/8.0/en/sql-prepared-statements.html (PREPARE Statement) ; https://dev.mysql.com/doc/refman/8.0/en/server-status-variables.html (Prepared_stmt_count, Com_stmt_*)

### `query_cache_lock_5_7`

- **Summary:** In 5.7 the query cache is a single mutex-protected structure: every table write invalidates its entries and lookups, inserts and RESET QUERY CACHE all need the cache lock, so a large cache or write-heavy load makes threads queue in 'Waiting for query cache lock'. Deprecated 5.7.20, removed in 8.0 (the 8.0 thread-state page has no such state). The 5.7 pages could not be fetched here; existence of the 5.7 state page was confirmed only through search results.
- **Versions:** 5.7 and earlier only; deprecated 5.7.20; removed in 8.0
- **Detection:** State regex ^(Waiting for query cache lock|Checking query cache for query|Storing result in query cache|invalidating query cache entries \(table\))$ (strings from 5.7 manual; verify) ; variables query_cache_type / query_cache_size ; status Qcache_hits, Qcache_inserts, Qcache_lowmem_prunes, Qcache_free_blocks, Qcache_not_cached; hit ratio Qcache_hits/(Qcache_hits+Com_select).
- **Severity:** Mutex contention, throughput collapse on multi-core
- **Source:** https://dev.mysql.com/doc/refman/5.7/en/query-cache-thread-states.html (Query Cache Thread States) ; https://dev.mysql.com/doc/refman/5.7/en/query-cache-configuration.html (Query Cache Configuration)

### `max_execution_time`

- **Summary:** MAX_EXECUTION_TIME(N ms) hint or the max_execution_time variable aborts only read-only SELECT statements, not DML, not statements in stored programs; value 0 means no limit. A timed-out statement returns error 3024.
- **Versions:** 8.0 and 8.4 (variable introduced 5.7.8 per general knowledge; hint documented in 8.0)
- **Detection:** Info regex /\*\+[^*]*MAX_EXECUTION_TIME\s*\(\s*\d+ ; slow-log Query_time clustering just under/at the configured cap; error 3024 text 'Query execution was interrupted, maximum statement execution time exceeded' (general knowledge, not on the hints page); variable max_execution_time = 0 (no protection) in SHOW VARIABLES.
- **Severity:** Missing guardrail; runaway SELECTs
- **Source:** https://dev.mysql.com/doc/refman/8.0/en/optimizer-hints.html (Optimizer Hints, MAX_EXECUTION_TIME)

### `kill_and_killed_state`

- **Summary:** KILL only sets a flag that the thread checks at specific points (after a block of rows for sorts, periodically in ALTER copy, after each row for UPDATE/DELETE); the thread shows State 'Killed' until it notices (and, if waiting on another thread's lock, until that is released). Killed non-transactional DML is not rolled back; the manual does not describe how long rolling back a big InnoDB transaction takes (common belief: can take as long as the work done).
- **Versions:** 5.7, 8.0, 8.4
- **Detection:** Processlist State = 'Killed' (Command Query or Killed) with growing Time; InnoDB status/innodb_trx shows the trx 'ROLLING BACK' (trx_state) with 'undo log entries' shrinking; disk write IO continues. Rule: Killed thread older than 60 s = rollback or lock wait in progress, don't kill again.
- **Severity:** Long unavailability of locks held by the rolling-back transaction; rollback storms
- **Source:** https://dev.mysql.com/doc/refman/8.0/en/kill.html (KILL Statement) ; https://dev.mysql.com/doc/refman/8.0/en/general-thread-states.html (Killed)

### `online_ddl_replica_lag`

- **Summary:** The ALTER runs on the source concurrently but replays on a replica as a single serial statement (and OPTIMIZE/ANALYZE are logged by default), so replica lag appears when the DDL finishes on the source.
- **Versions:** 5.7, 8.0, 8.4
- **Detection:** Seconds_Behind_Source jump right after an ALTER finished on the source; on the replica processlist: SQL thread (User 'system user') running ALTER with Time large, State per the ALTER ('altering table', 'copy to tmp table'). Source documentation does not mention replication timing on the DDL pages read: inference.
- **Severity:** Replica lag
- **Source:** https://dev.mysql.com/doc/refman/8.0/en/innodb-online-ddl-performance.html ; https://dev.mysql.com/doc/refman/8.0/en/optimize-table.html (Replication)


## Optimizer quirks

### `stale_index_statistics`

- **Summary:** InnoDB persistent stats are auto-recalculated in the background only after more than 10% of rows changed, sampling innodb_stats_persistent_sample_pages (default 20) pages per index, so after smaller changes, bulk loads, or with auto-recalc off the optimizer works on stale cardinalities and can pick bad plans. ANALYZE TABLE forces a recalculation (needs flush on <8.0.24).
- **Versions:** 5.7, 8.0, 8.4 (same defaults)
- **Detection:** Variables innodb_stats_persistent, innodb_stats_auto_recalc (OFF is a risk), innodb_stats_persistent_sample_pages; mysql.innodb_table_stats.last_update far older than recent bulk DML (not in captures usually). Slow log: sudden Rows_examined growth for a stable query after a big data change. Otherwise not directly detectable.
- **Severity:** Plan regressions
- **Source:** https://dev.mysql.com/doc/refman/8.0/en/innodb-persistent-stats.html (Configuring Persistent Optimizer Statistics Parameters)

### `range_optimizer_max_mem_size`

- **Summary:** Range optimization of long IN()/OR lists (each IN literal is an OR term, M x N for two IN lists, about 230 bytes per OR term) stops when range_optimizer_max_mem_size is exceeded, and the optimizer falls back to other access methods including a full table scan, with warning 3170 only visible in the client.
- **Versions:** 5.7.9+, 8.0, 8.4 (default 8388608 per general knowledge: not stated on the page read)
- **Detection:** Info length / regex (?i)\bin\s*\(([^,)]*,){500,} or many OR; slow log Rows_examined approx table size for a query with a long IN; warning text 'Memory capacity of N bytes for 'range_optimizer_max_mem_size' exceeded. Range optimization was not done for this query.' (client-side). With sql_safe_updates=ON and UPDATE/DELETE: error instead of warning.
- **Severity:** Full scans on large IN lists
- **Source:** https://dev.mysql.com/doc/refman/8.0/en/range-optimization.html (Limiting Memory Use for Range Optimization)

### `eq_range_index_dive_limit`

- **Summary:** For equality ranges (IN lists) the optimizer does two index dives per value; past eq_range_index_dive_limit values it uses index statistics instead (cheaper, less accurate). Large IN lists with a high limit make planning slow, and with low limit give poor estimates. In 8.0 dives are skipped only in a narrow case with FORCE INDEX.
- **Versions:** 5.7, 8.0, 8.4 (default 200: general knowledge; page does not state it)
- **Detection:** State 'statistics' or 'optimizing' with Time > 0 on statements whose Info has a very long IN list; variable eq_range_index_dive_limit (0 = always dive).
- **Severity:** Planning latency, mis-estimated plans
- **Source:** https://dev.mysql.com/doc/refman/8.0/en/range-optimization.html (Equality Range Optimization of Many-Valued Comparisons)

### `histograms_absent`

- **Summary:** MySQL 8.0 can build column histograms (ANALYZE TABLE ... UPDATE HISTOGRAM) to estimate selectivity of unindexed columns; they are never created automatically and are not refreshed by DML. 5.7 has none. Without them the optimizer uses defaults for non-indexed filter selectivity.
- **Versions:** 8.0+ only (8.0.19 InnoDB sampling; 8.0.31 USING DATA)
- **Detection:** Not detectable from these sources (INFORMATION_SCHEMA.COLUMN_STATISTICS is not in the captures). Indirect: version >= 8.0 with joins on unindexed columns in slow log and large Rows_examined.
- **Severity:** Plan quality only
- **Source:** https://dev.mysql.com/doc/refman/8.0/en/optimizer-statistics.html (Optimizer Statistics: Histogram Statistics) ; https://dev.mysql.com/doc/refman/8.0/en/analyze-table.html

### `index_merge_pitfalls`

- **Summary:** Index merge (union, sort_union, intersection) combines several single-column range scans; sort_union must fetch and sort all row ids before returning rows. It often signals a missing composite index; can be disabled via optimizer_switch index_merge*.
- **Versions:** 5.7, 8.0, 8.4
- **Detection:** Not detectable from these sources without EXPLAIN. Weak signals: Info regex (?i)\bor\b spanning different columns in WHERE; slow-log Rows_examined >> Rows_sent; Handler_read_next high; optimizer_switch value contains index_merge=on.
- **Severity:** Plan quality; high handler reads
- **Source:** https://dev.mysql.com/doc/refman/8.0/en/index-merge-optimization.html (Index Merge Optimization)

### `adaptive_hash_index_contention`

- **Summary:** The adaptive hash index can become a contention point under many concurrent joins; contention shows in InnoDB status SEMAPHORES as waits on rw-latches created in btr0sea.c; the manual advises disabling it or raising innodb_adaptive_hash_index_parts (default 8). 8.4 changes the default to OFF (was ON).
- **Versions:** 5.7/8.0 ON; 8.4 OFF
- **Detection:** InnoDB status SEMAPHORES: 'created in file btr0sea.cc' (regex btr0sea\.c) with 'lock on RW-latch' wait counts and many threads waiting; variable innodb_adaptive_hash_index and innodb_adaptive_hash_index_parts; 'Hash table size ..., used cells' in INSERT BUFFER AND ADAPTIVE HASH INDEX section.
- **Severity:** CPU spin/latch contention, concurrency cliffs
- **Source:** https://dev.mysql.com/doc/refman/8.0/en/innodb-adaptive-hash.html (Adaptive Hash Index) ; https://dev.mysql.com/doc/refman/8.4/en/mysql-nutshell.html (changed defaults)

### `temptable_8_4_defaults`

- **Summary:** 8.4 changes TempTable defaults: temptable_max_ram becomes 3% of RAM (1-4 GiB, was 1 GiB), temptable_use_mmap OFF and temptable_max_mmap 0, so overflow goes straight to on-disk InnoDB and is counted in Created_tmp_disk_tables (unlike mmap overflow in 8.0). Ratios that were quiet on 8.0 may rise after upgrade.
- **Versions:** 8.0 vs 8.4
- **Detection:** Compare variables temptable_max_ram / temptable_max_mmap / temptable_use_mmap and version; step change in Created_tmp_disk_tables rate across an upgrade boundary (PMM).
- **Severity:** Apparent regression after upgrade
- **Source:** https://dev.mysql.com/doc/refman/8.4/en/mysql-nutshell.html (Changed TempTable defaults) ; https://dev.mysql.com/doc/refman/8.0/en/internal-temporary-tables.html
