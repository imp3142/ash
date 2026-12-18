# PXC quirks for ASH rules

Quirks of Percona XtraDB Cluster (5.7, 8.0, 8.4) that cause performance or availability problems and that can be spotted in offline captures (pt-stalk processlist, InnoDB status, mysqladmin extended-status series incl. wsrep_*, global variables incl. wsrep_provider_options, PMM metrics, error logs, slow logs).

Sources: primary = docs.percona.com PXC pages (fetched in December 2026; 8.0 pages carry an EOL banner for July 2026). Where the docs are silent, exact strings were taken from the PXC and Galera source code on GitHub and marked 'Source:'. Anything marked SECONDARY is a blog, forum, bug report or third-party page. Processlist state strings are not documented by Percona at all, so all of them come from source or the 2017 Percona blog post, and 8.x strings may show with or without the trailing seqno in brackets.

52 entries.


## DDL and OSU method

### toi_ddl_cluster_stall

- **area**: DDL and OSU method
- **summary**: Under the default Total Order Isolation, a DDL is replicated as a statement and applied on every node at the same point of the global order. Commits cluster-wide wait behind it, so a long ALTER on a big table stalls writes on all nodes for its whole duration, and the slowest node sets the length.
- **versions affected**: 5.7, 8.0, 8.4 (TOI is the default everywhere; wsrep_OSU_method default TOI)
- **detection**: Variable: wsrep_OSU_method = 'TOI' (global and session). Processlist on the originating node: State matches ^wsrep: (preparing for TO isolation|initiating TOI for write set|TO isolation initiated|completed TO isolation)( \(-?\d+\))?$ (5.7 shows only 'wsrep: initiating TOI for write set (N)' and 'wsrep: completed TOI write set (N)') with Info matching ^(ALTER|CREATE|DROP|OPTIMIZE|ANALYZE|TRUNCATE|RENAME) and a large Time. On other nodes: applier threads (User='system user', Command='Sleep' or 'Query') with State 'wsrep: applying TOI write set' / 'wsrep: committing TOI write set'. User statements pile up in 'Waiting for table metadata lock' or sit in 'wsrep: replicating and certifying write set'. Counters: wsrep_last_committed stops advancing while wsrep_local_recv_queue grows on non-origin nodes; wsrep_flow_control_paused rises. Slow query log: Query_time of the DDL.
- **severity hint**: Cluster-wide write stall; client timeouts, connection pile-up, flow control; commits at the end may return 1213 deadlock for long transactions that touched the table.
- **source**: https://docs.percona.com/percona-xtradb-cluster/8.0/toi.html (Total Order Isolation: 'Blocking Commits'); https://docs.percona.com/percona-xtradb-cluster/8.0/online-schema-upgrade.html (comparison table)

### toi_processlist_states

- **area**: DDL and OSU method
- **summary**: TOI and NBO write sets show distinct processlist states on the originating session and on the appliers. These strings are the way to tell a schema change in flight from ordinary load. Strings differ between 5.7 and 8.x.
- **versions affected**: 5.7: only 'wsrep: initiating TOI for write set (N)' and 'wsrep: completed TOI write set (N)'. 8.0/8.4 add 'wsrep: preparing for TO isolation', 'wsrep: TO isolation initiated', 'wsrep: completed TO isolation', applier 'wsrep: applying TOI write set' / 'wsrep: committing TOI write set' / 'wsrep: TOI committed write set', and the NBO equivalents.
- **detection**: Processlist State regex (8.x): ^wsrep: (preparing for TO isolation|TO isolation initiated|completed TO isolation|initiating (TOI|NBO) for write set|(applying|applied|committing|completed) (TOI|NBO) write set|TOI committed write set|NBO committed write set)  (the code builds the text with the seqno in brackets, e.g. 'wsrep: initiating TOI for write set (123)', but the Performance Schema stage name overrides it without the number in 8.x, so make '( \(-?\d+\))?' optional). 5.7: ^wsrep: (initiating|completed) TOI write set \(\d+\)$ and ^wsrep: applying write-set \(\d+\)$ for appliers executing DDL. Not documented on docs.percona.com; strings taken from source.
- **severity hint**: Informational marker for the stall in toi_ddl_cluster_stall.
- **source**: https://github.com/percona/percona-xtradb-cluster/tree/8.0/sql (source code, wsrep_mysqld.cc, wsrep_high_priority_service.cc, mysqld.cc PSI_stage_info definitions, branches 5.7/8.0/8.4); not covered by the docs

### toi_metadata_lock_interaction

- **area**: DDL and OSU method
- **summary**: A TOI DDL needs a metadata lock on the table on every node. It is applied by a high-priority (brute-force) applier that aborts local transactions holding conflicting locks, while ordinary sessions that arrive later queue behind it. Long open transactions on the table therefore get rolled back by the DDL, and an MDL wait on one node delays the whole cluster.
- **versions affected**: 5.7, 8.0, 8.4
- **detection**: Processlist State = 'Waiting for table metadata lock' (Info = the blocked statement) accompanying a TOI State on the same table. Error log lines (wsrep_log_conflicts=ON, or at info level): 'MDL BF-BF conflict' and 'cluster conflict due to high priority abort for threads:' followed by thread dumps. Counter wsrep_local_bf_aborts increases; clients see ERROR 1213 (40001) Deadlock found when trying to get lock. In 8.0.21+ the 'Waiting for table metadata lock' wait can also include the internal shared lock taken by INPLACE ALTER.
- **severity hint**: Aborted client transactions, stalled sessions; in the worst case a cluster-wide hang while appliers wait for MDL.
- **source**: https://docs.percona.com/percona-xtradb-cluster/8.0/limitation.html (INPLACE ALTER shared lock); error text from source code wsrep_mysqld.cc (MDL BF-BF conflict). Docs thin on MDL under TOI.

### rsu_desync_schema_drift

- **area**: DDL and OSU method
- **summary**: In Rolling Schema Upgrade the DDL is not replicated: the node desyncs from the group, runs the DDL alone, then catches up. The rest of the cluster is unaffected but the node runs behind, nodes have different schemas meanwhile, and gcache must hold every write set missed or the rejoin becomes an SST. Forgetting to reset the session/global method leaves later DDL unreplicated.
- **versions affected**: 5.7, 8.0, 8.4
- **detection**: Variable wsrep_OSU_method = 'RSU' (global is the danger; session is normal). wsrep_local_state_comment = 'Donor/Desynced' on the altering node while it runs, then 'Joined' then 'Synced'. wsrep_local_recv_queue climbs afterwards. Processlist on that node: long ALTER with ordinary State (e.g. 'altering table', 'copy to tmp table'), no wsrep TOI states. Error log: 'Shifting SYNCED -> DONOR/DESYNCED' then 'Shifting DONOR/DESYNCED -> JOINED' and 'Member N.N (name) synced with group'. If gcache is too small: 'Requesting state transfer' with SST on rejoin. Schema differing between nodes is not visible in one capture.
- **severity hint**: Reduced cluster capacity (one node out), possible forced SST, divergent schemas and apply errors ('Event N Write_rows apply failed') if the change is not compatible.
- **source**: https://docs.percona.com/percona-xtradb-cluster/8.0/rsu.html and https://docs.percona.com/percona-xtradb-cluster/8.0/online-schema-upgrade.html (comparison table: node desynchronizes, flow control disabled, gcache must hold changes)

### nbo_limits

- **area**: DDL and OSU method
- **summary**: Non-Blocking Operations let ALTER TABLE, ALTER INDEX, CREATE INDEX and DROP INDEX run on all nodes without blocking commits for their whole duration, because the metadata lock is taken late. Restrictions: enabled per session only, no two conflicting DDLs on the same table, the table being altered is unusable by others, and an SST fails while an NBO is in progress. lock_wait_timeout should be lowered.
- **versions affected**: 8.0.25-15.1 onwards (tech preview in 8.0; check release notes for 8.4)
- **detection**: Variable: wsrep_OSU_method = 'NBO' on the session (visible only per session; globally in the variables dump look at the global value). Processlist State on origin: 'wsrep: preparing for TO isolation' / 'wsrep: initiating NBO for write set' / 'wsrep: NBO initiated for write set' / 'wsrep: completed NBO write set'; appliers: 'wsrep: applying NBO write set', 'wsrep: committing NBO write set'. Error log: SST/state-transfer failure text while the NBO runs. lock_wait_timeout = 31536000 (default) with NBO is a flag. ('Creating NBO applier for write-set' appears in applier thread info.)
- **severity hint**: Failed joins (SST aborted), long unbounded metadata lock waits if lock_wait_timeout is left at the default.
- **source**: https://docs.percona.com/percona-xtradb-cluster/8.0/nbo.html (Non-Blocking Operations)

### osu_method_non_toi_global

- **area**: DDL and OSU method
- **summary**: pt-online-schema-change and the default TOI semantics assume wsrep_OSU_method=TOI. A node left on RSU (or NBO) globally silently stops replicating DDL, giving schema drift that shows up later as apply failures.
- **versions affected**: 5.7, 8.0, 8.4
- **detection**: SHOW GLOBAL VARIABLES: wsrep_OSU_method != 'TOI'. Compare across nodes if more than one capture is available. Error log: 'Event N (Write_rows|Update_rows|Delete_rows) apply failed: <code>, seqno N' on nodes with a differing schema, followed by 'Inconsistency detected' / node leaves the cluster.
- **severity hint**: Cluster inconsistency, node crash/eject, forced SST.
- **source**: https://docs.percona.com/percona-xtradb-cluster/8.0/online-schema-upgrade.html; the apply-failed message is from source code wsrep_applier.cc

### pt_osc_on_pxc

- **area**: DDL and OSU method
- **summary**: pt-online-schema-change works on PXC only for InnoDB tables and with wsrep_OSU_method=TOI (it exits otherwise, checks cannot be disabled). Its chunk copy and triggers generate many write sets and large replication traffic; use --max-flow-ctl to make it pause when flow control is active. Its final RENAME TABLE is itself a TOI DDL. On PXC 8.0+ the replica-lag check does not work because STATEMENT binlog is not supported.
- **versions affected**: 5.7 (5.5.28+ per tool doc), 8.0, 8.4
- **detection**: Processlist Info matching INSERT LOW_PRIORITY IGNORE INTO `<db>`.`_<table>_new` or trigger-driven statements on `_<table>_new` (pt-osc naming convention; tool behaviour, not from PXC docs), triggers named pt_osc_<db>_<table>_(ins|upd|del) in a schema dump. Counters: wsrep_flow_control_paused > 0 and rising wsrep_flow_control_sent during the copy.
- **severity hint**: Flow control throttling, higher cert failures on the altered table, lag on slow nodes.
- **source**: https://docs.percona.com/percona-toolkit/pt-online-schema-change.html (section Percona XtraDB Cluster, option --max-flow-ctl)

### gh_ost_on_pxc

- **area**: DDL and OSU method
- **summary**: gh-ost is generally reported as unusable on Galera/PXC because its cut-over uses table locking and rename tricks and because it reads the binary log; Percona recommends pt-online-schema-change or TOI/NBO. Third-party sources only.
- **versions affected**: all
- **detection**: Processlist Info like gh-ost's ghost table names (`_<table>_gho`, `_<table>_ghc`, `_<table>_del`) and its cut-over 'LOCK TABLES'; under pxc_strict_mode=ENFORCING the LOCK TABLES fails. Not otherwise detectable.
- **severity hint**: Failed or stuck migration; locks refused in strict mode.
- **source**: SECONDARY: https://www.bytebase.com/blog/gh-ost-limitations/ ; https://gonlo2.github.io/blog/en/blog/2020-03-04-why-dont-you-see-ghosts-in-galeras ; GitHub gh-ost PR #780. Not stated in the Percona docs.

### inplace_alter_lock_none

- **area**: DDL and OSU method
- **summary**: From 5.7.32-13.47 and 8.0.21 INPLACE ALTER TABLE takes an internal shared lock on PXC and LOCK=NONE is rejected; this avoids a hang between an INPLACE ALTER and concurrent DML but means DML on the table is blocked for the ALTER.
- **versions affected**: 5.7.32-13.47+, 8.0.21+, 8.4
- **detection**: Processlist Info matching ALTER TABLE .* LOCK\s*=\s*NONE; slow log/error 'LOCK=NONE is not supported'. Sessions in 'Waiting for table metadata lock' on the altered table.
- **severity hint**: Blocked DML on the table; application errors when LOCK=NONE is used.
- **source**: https://docs.percona.com/percona-xtradb-cluster/8.0/limitation.html (Percona XtraDB Cluster limitations, 'Explicit locking' / ALTER notes); https://docs.percona.com/percona-xtradb-cluster/5.7/limitation.html

### tablespace_import_export

- **area**: DDL and OSU method
- **summary**: ALTER TABLE ... IMPORT/EXPORT TABLESPACE and DISCARD TABLESPACE are not replicated consistently; running them on one node only causes inconsistency. pxc_strict_mode refuses DISCARD/IMPORT TABLESPACE under ENFORCING and MASTER.
- **versions affected**: 5.7, 8.0, 8.4
- **detection**: Processlist Info/slow log regex ALTER TABLE .* (DISCARD|IMPORT) TABLESPACE, FLUSH TABLES .* FOR EXPORT. Error log in strict mode: error referring to pxc_strict_mode and 'DISCARD/IMPORT TABLESPACE'.
- **severity hint**: Data divergence between nodes.
- **source**: https://docs.percona.com/percona-xtradb-cluster/8.0/limitation.html; https://docs.percona.com/percona-xtradb-cluster/8.0/strict-mode.html (DISCARD/IMPORT TABLESPACE)


## Large transactions

### max_ws_size_exceeded

- **area**: Large transactions
- **summary**: A write set larger than wsrep_max_ws_size (default 2 GB, upper bound 2 GB) or with more rows than wsrep_max_ws_rows (default 0 = unlimited, max 1048576) is refused at commit, rolling the transaction back. Also applies to a DDL write set ('Maximum size exceeded'). The Galera provider enforces repl.max_ws_size separately; wsrep_max_ws_size is copied into it unless set in provider options.
- **versions affected**: 5.7, 8.0, 8.4 (docs disagree on 5.7 default; verify the actual value from the variable dump)
- **detection**: Variables: wsrep_max_ws_size, wsrep_max_ws_rows, wsrep_provider_options repl.max_ws_size. Error log (PXC): 'transaction size limit (<N>) exceeded: <size>' and for DDL 'TO isolation failed for: <code>, schema: <db>, sql: <stmt>. Maximum size exceeded.'; Galera provider: 'Maximum writeset size exceeded by <N>'. Client error: ER_ERROR_DURING_COMMIT (1180, 'Got error N during COMMIT') carrying the WSREP size-exceeded text (exact client text not verified). Processlist: large DELETE/UPDATE/INSERT...SELECT with high Time and State 'updating'/'wsrep: replicating and certifying write set'.
- **severity hint**: Failed large batch jobs, retry storms; can be a symptom of an unbatched DELETE/UPDATE.
- **source**: https://docs.percona.com/percona-xtradb-cluster/8.0/wsrep-system-index.html (wsrep_max_ws_size, wsrep_max_ws_rows); https://docs.percona.com/percona-xtradb-cluster/8.0/limitation.html; message strings from source (wsrep_client_service.cc, wsrep_mysqld.cc, galera replicator_smm.cpp)

### large_transaction_apply_stall

- **area**: Large transactions
- **summary**: A transaction is replicated only at commit, then certified and applied as one unit on every node; a huge DELETE/UPDATE batch therefore causes a long apply on the other nodes, a growing receive queue, and flow control, and its rollback after a certification failure wastes all the work. Batching to a few thousand rows is the usual remedy; streaming replication is the alternative.
- **versions affected**: 5.7, 8.0, 8.4
- **detection**: Processlist on the origin: statement Info matching ^(DELETE|UPDATE|INSERT .* SELECT|REPLACE .* SELECT) with Time > threshold; on peers: applier threads (User='system user') with State matching ^wsrep: (applying write set|updating rows|deleting rows|writing rows)( \(\d+\))?$ and a large Time. Counters: sharp jump in wsrep_replicated_bytes per replicated txn (bytes/wsrep_replicated delta), wsrep_local_recv_queue(_avg) spike on peers, wsrep_flow_control_sent rising on the applying node. InnoDB status: 'TRANSACTIONS' list with a very large undo log entries count on an active txn.
- **severity hint**: Flow control, replication delay, commit-time deadlock errors.
- **source**: https://docs.percona.com/percona-xtradb-cluster/8.0/limitation.html (Transaction size, conflicts at commit); https://docs.percona.com/percona-xtradb-cluster/8.4/wsrep-system-index.html (streaming replication recommended for large transactions)

### streaming_replication_costs

- **area**: Large transactions
- **summary**: Streaming replication (Galera 4, PXC 8.0) splits a transaction into fragments (wsrep_trx_fragment_size in bytes/rows/statements) replicated and certified while the transaction runs. It avoids the size limit and late conflicts but takes locks early on all nodes, stores fragments in a table (wsrep_SR_store=table), and rolling back costs a rollback on every node.
- **versions affected**: 8.0 (fragments table and settings), 8.4; not in 5.7
- **detection**: Variables: wsrep_trx_fragment_size > 0 and wsrep_trx_fragment_unit (bytes|rows|statements); wsrep_SR_store. Set per session, or via SET_VAR hints from 8.0.26-16. Slow log / processlist Info with SET SESSION wsrep_trx_fragment_size. Applier State seen on every node during the txn: 'wsrep: applying write set'. The streaming log table is mysql.wsrep_streaming_log (name from Galera docs; secondary).
- **severity hint**: More overhead per transaction; long streaming transactions block other writers on the touched rows on all nodes.
- **source**: https://docs.percona.com/percona-xtradb-cluster/8.0/wsrep-system-index.html (wsrep_trx_fragment_size, wsrep_trx_fragment_unit, wsrep_SR_store); SECONDARY for the log table: galeracluster/MariaDB streaming replication documentation

### load_data_splitting

- **area**: Large transactions
- **summary**: With wsrep_load_data_splitting=ON, LOAD DATA is committed in chunks of 10,000 rows. If the load fails midway earlier chunks remain committed, and with autocommit=0 the splitting does not behave as expected.
- **versions affected**: 5.7, 8.0 (default ON); 8.4 not verified
- **detection**: Variable wsrep_load_data_splitting; processlist Info matching ^LOAD DATA (LOCAL )?INFILE; applier streams of 10,000-row write sets (wsrep_replicated delta per time with bytes/txn constant).
- **severity hint**: Partial data after failure; bursty replication.
- **source**: https://docs.percona.com/percona-xtradb-cluster/8.0/wsrep-system-index.html (wsrep_load_data_splitting); https://docs.percona.com/percona-xtradb-cluster/8.0/limitation.html


## Certification conflicts and BF aborts

### cert_failure_deadlock_on_commit

- **area**: Certification conflicts and BF aborts
- **summary**: Because certification is first-write-wins and the applied (replicated) transaction always wins, a local transaction that touches rows changed by an earlier write set fails at COMMIT with 1213 Deadlock found, even if it never saw a lock wait.
- **versions affected**: 5.7, 8.0, 8.4
- **detection**: Counters: rate of wsrep_local_cert_failures / wsrep_replicated, and rate of wsrep_local_bf_aborts. Error log: 'WSREP: ... conflict' lines when wsrep_log_conflicts=ON (cluster-conflict lines; the exact certification-failure wording was not verified) and cert.log_conflicts=yes. Client: ERROR 1213 (40001) Deadlock found when trying to get lock; try restarting transaction on COMMIT. InnoDB status 'LATEST DETECTED DEADLOCK' may be absent since the conflict is not an InnoDB deadlock.
- **severity hint**: Application errors, retries, wasted work; rises with multi-writer workloads.
- **source**: https://docs.percona.com/percona-xtradb-cluster/8.0/certification.html; https://docs.percona.com/percona-xtradb-cluster/8.0/limitation.html (error 1213 at commit); https://docs.percona.com/percona-xtradb-cluster/8.0/monitoring.html

### bf_abort_local_transaction

- **area**: Certification conflicts and BF aborts
- **summary**: A brute-force abort happens when an applier (or TOI DDL) needs a lock held by a local open transaction; the local transaction is killed and rolled back on the spot. Long open transactions on write-hot tables are the victims.
- **versions affected**: 5.7, 8.0, 8.4
- **detection**: wsrep_local_bf_aborts counter rate. Aborter thread states: 'wsrep: aborter active' / 'wsrep aborter active' (8.x: 'wsrep: aborter active' PSI stage; thread_proc_info 'wsrep aborter active'), 'wsrep: rolling back' / 'wsrep: rolling back write set (N)'. Error log when wsrep_log_conflicts=ON: 'cluster conflict due to high priority abort for threads:' with 'Winning thread:' / 'Victim thread:' blocks. Client sees 1213 or ER_QUERY_INTERRUPTED/ lost connection.
- **severity hint**: Aborted sessions, increased latency; DDL on busy tables.
- **source**: https://docs.percona.com/percona-xtradb-cluster/8.0/wsrep-status-index.html (wsrep_local_bf_aborts); strings from source (wsrep_thd.cc, wsrep_mysqld.cc)

### hotspot_rows_multi_writer

- **area**: Certification conflicts and BF aborts
- **summary**: Writing the same rows (counters, queue tables, sequence tables, session rows) from several nodes at once produces constant certification failures. The documented remedy is to send writes for a given hot set to one node (e.g. ProxySQL/HAProxy single-writer) or use pxc_strict_mode=MASTER on a single-writer setup.
- **versions affected**: all
- **detection**: Ratio wsrep_local_cert_failures_delta / wsrep_replicated_delta (> ~1% is notable, > 10% is severe); simultaneous rise in wsrep_local_bf_aborts. wsrep_received delta across nodes indicates writes are coming from several nodes. Slow log statements against the same table repeated in 1213 retries.
- **severity hint**: Throughput loss and retry storms.
- **source**: https://docs.percona.com/percona-xtradb-cluster/8.0/certification.html (first write wins); https://docs.percona.com/percona-xtradb-cluster/8.0/strict-mode.html (MASTER mode meant for single-node writes)

### autocommit_retry_hides_conflicts

- **area**: Certification conflicts and BF aborts
- **summary**: wsrep_retry_autocommit (default 1, session) re-executes an autocommit statement that fails certification; it hides conflicts (they show only in wsrep_local_cert_failures) and does not apply to multi-statement transactions.
- **versions affected**: 5.7, 8.0, 8.4
- **detection**: Variable wsrep_retry_autocommit; counter wsrep_local_cert_failures rising with few client-visible 1213 errors. Processlist State 'wsrep: replaying transaction'/'wsrep: replayed write set' marks BF abort replays on the same node.
- **severity hint**: Latency spikes without errors; masked hotspots.
- **source**: https://docs.percona.com/percona-xtradb-cluster/8.0/wsrep-system-index.html (wsrep_retry_autocommit)

### transaction_replay_state

- **area**: Certification conflicts and BF aborts
- **summary**: When a local transaction is BF-aborted after it has already been replicated and certified, the node replays it locally. If the replay fails the node logs trx_replay failed. A thread stays in the replaying states while that happens.
- **versions affected**: 5.7 ('wsrep: replaying write set (N)'), 8.0/8.4 ('wsrep: replaying transaction', 'wsrep: replayed write set')
- **detection**: Processlist State matching ^wsrep: replay(ing|ed) (transaction|write set)( \(\d+\))?$. Error log: 'trx_replay failed for: <code>, schema: <db>, query: <stmt>' (8.x), 'releasing table lock for replaying (N)'.
- **severity hint**: Rare; indicates heavy conflict activity; failed replay can crash the node.
- **source**: Source code: https://github.com/percona/percona-xtradb-cluster/blob/8.0/sql/wsrep_high_priority_service.cc (no docs page)


## Flow control and applying

### fc_paused_fraction

- **area**: Flow control and applying
- **summary**: wsrep_flow_control_paused is the fraction of time replication was paused by flow control since the last status read/FLUSH STATUS, wsrep_flow_control_paused_ns the cumulative nanoseconds. A value near 1 means the cluster is effectively write-stalled.
- **versions affected**: 5.7, 8.0, 8.4
- **detection**: From mysqladmin extended-status series: delta(wsrep_flow_control_paused_ns) / elapsed_ns (derive elapsed from Uptime, not a fixed step); or wsrep_flow_control_paused directly (note it is relative to the last query, so the mysqladmin value reflects the interval). Thresholds: > 0.01 worth noting, > 0.1 serious. Also wsrep_flow_control_status, wsrep_flow_control_requested.
- **severity hint**: Cluster-wide write throttling; latency.
- **source**: https://docs.percona.com/percona-xtradb-cluster/8.0/wsrep-status-index.html (wsrep_flow_control_paused, _paused_ns)

### fc_slow_node_identification

- **area**: Flow control and applying
- **summary**: Flow control events are sent by the node whose receive queue exceeded gcs.fc_limit and are received by all others. The node with growing wsrep_flow_control_sent is the slow applier; the others only show growing wsrep_flow_control_recv. These counters do not reset on read (only on restart).
- **versions affected**: 5.7, 8.0, 8.4
- **detection**: Per node: delta(wsrep_flow_control_sent) > 0 => this node is the culprit; delta(wsrep_flow_control_recv) > 0 with sent flat => victim. Companion: wsrep_local_recv_queue_avg > 0.5 and wsrep_local_recv_queue at or above gcs.fc_limit (from wsrep_provider_options, default 100, scaled with node count unless gcs.fc_master_slave). Applier state: 'wsrep: applying write set' with a big Time, InnoDB status showing log/IO waits, slow disk (PMM node_disk metrics).
- **severity hint**: Whole-cluster throttling caused by one slow node (hardware, IO, big transaction).
- **source**: https://docs.percona.com/percona-xtradb-cluster/8.0/wsrep-status-index.html; https://docs.percona.com/percona-xtradb-cluster/8.0/wsrep-provider-index.html (gcs.fc_limit, gcs.fc_factor, gcs.fc_master_slave); https://docs.percona.com/percona-xtradb-cluster/8.0/limitation.html (slowest node limits throughput)

### recv_send_queue

- **area**: Flow control and applying
- **summary**: A non-zero average receive queue means the node applies write sets more slowly than it receives them; a non-zero send queue points at network/throttling. Both should be near zero in a healthy cluster.
- **versions affected**: 5.7, 8.0, 8.4
- **detection**: wsrep_local_recv_queue_avg > 0 sustained, wsrep_local_recv_queue trending up, wsrep_local_send_queue_avg significantly > 0. PMM: mysql_global_status_wsrep_local_recv_queue(_avg) and send queue.
- **severity hint**: Replication lag, then flow control, stale reads on that node.
- **source**: https://docs.percona.com/percona-xtradb-cluster/8.0/wsrep-status-index.html; https://docs.percona.com/percona-xtradb-cluster/8.0/monitoring.html

### applier_threads_parallelism

- **area**: Flow control and applying
- **summary**: wsrep_applier_threads (formerly wsrep_slave_threads, deprecated from 8.0.26-16, default 1) sets parallel apply threads. Parallelism is capped by wsrep_cert_deps_distance (average count of write sets that can be applied in parallel) and wsrep_apply_oooe; adding threads beyond that does nothing, while 1 thread with a large distance and a growing queue is the classic under-configuration.
- **versions affected**: 5.7 (wsrep_slave_threads), 8.0.26-16+ (applier name; old name deprecated), 8.4 (old name still listed as deprecated)
- **detection**: Variables wsrep_applier_threads / wsrep_slave_threads; counters wsrep_cert_deps_distance (use average), wsrep_apply_oooe, wsrep_local_recv_queue_avg. Processlist: number of threads with User='system user' and State matching ^wsrep applier (idle|committed)$ or 'wsrep: applying write set'. Rule of thumb: applier_threads < min(cert_deps_distance, cpu cores) with recv queue growing.
- **severity hint**: Apply lag, flow control with idle CPU.
- **source**: https://docs.percona.com/percona-xtradb-cluster/8.0/wsrep-system-index.html (wsrep_applier_threads, deprecation note); https://docs.percona.com/percona-xtradb-cluster/8.0/wsrep-status-index.html (wsrep_cert_deps_distance, wsrep_apply_oooe); https://docs.percona.com/percona-xtradb-cluster/8.0/threading-model.html

### wsrep_desync_on

- **area**: Flow control and applying
- **summary**: With wsrep_desync=ON a node is taken out of flow control so its queue can grow without throttling others; used for backups and RSU. Left on, the node lags indefinitely and must catch up or rejoin via IST/SST.
- **versions affected**: 5.7, 8.0, 8.4
- **detection**: Variable wsrep_desync = ON (global); wsrep_local_state_comment = 'Donor/Desynced' without an SST in progress (compare against error log for 'Shifting SYNCED -> DONOR/DESYNCED' and no 'Initiating SST/IST transfer on DONOR side'); wsrep_local_recv_queue large; wsrep_flow_control_sent = 0 on that node.
- **severity hint**: Stale data on the node, risk of falling out of gcache.
- **source**: https://docs.percona.com/percona-xtradb-cluster/8.0/wsrep-system-index.html (wsrep_desync)

### slowest_node_sets_throughput

- **area**: Flow control and applying
- **summary**: Write throughput is bounded by the slowest node, so unequal hardware, an idle-cache node, a node running a backup or a node on a slower disk throttles every writer.
- **versions affected**: all
- **detection**: Compare, across nodes if available, wsrep_flow_control_sent deltas, InnoDB log/IO waits, wsrep_local_recv_queue_avg; PMM disk latency per node.
- **severity hint**: Cluster-wide latency.
- **source**: https://docs.percona.com/percona-xtradb-cluster/8.0/limitation.html (Percona XtraDB Cluster limitations, cluster design)


## pxc_strict_mode

### strict_mode_level

- **area**: pxc_strict_mode
- **summary**: pxc_strict_mode has DISABLED, PERMISSIVE (warn), ENFORCING (default, refuse) and MASTER (like ENFORCING but explicit table locking is allowed). A node running DISABLED or PERMISSIVE silently allows unsupported statements. Mixed major versions in ENFORCING/MASTER block writes.
- **versions affected**: 5.7, 8.0, 8.4 (default ENFORCING; standalone/bootstrap default DISABLED)
- **detection**: SHOW GLOBAL VARIABLES pxc_strict_mode. Error: ERROR 1105 (HY000): Percona-XtraDB-Cluster prohibits use of multiple major versions while accepting write workload with pxc_strict_mode = ENFORCING or MASTER. Error log warnings in PERMISSIVE mention pxc_strict_mode in text.
- **severity hint**: Unsupported statements slip in (DISABLED/PERMISSIVE) or are rejected after upgrade (ENFORCING).
- **source**: https://docs.percona.com/percona-xtradb-cluster/8.0/strict-mode.html

### strict_mode_primary_key

- **area**: pxc_strict_mode
- **summary**: Replicated InnoDB tables need an explicit primary key. ENFORCING/MASTER force sql_require_primary_key=ON and reject CREATE/ALTER that leave a table without one; DELETE on a table without one is unsupported. Without a PK Galera hashes the full row for the key, which is slow and conflict-prone (wsrep_certify_nonPK=ON).
- **versions affected**: 5.7 (DELETE on no-PK unsupported), 8.0, 8.4 (sql_require_primary_key forced)
- **detection**: Variable sql_require_primary_key = OFF with pxc_strict_mode in DISABLED/PERMISSIVE; wsrep_certify_nonPK. Error: ERROR 3750 (HY000) Unable to create or change a table without a primary key... (MySQL 8.0 message). Error log: 'Setting sql_require_primary_key=ON because pxc_strict_mode is being changed to ENFORCING.' and 'Cannot set sql_require_primary_key=OFF while pxc_strict_mode is ENFORCING.' Schema inventory (information_schema) for tables without PK, if present.
- **severity hint**: Slow apply of large DML on no-PK tables, replication lag, errors on DDL.
- **source**: https://docs.percona.com/percona-xtradb-cluster/8.0/strict-mode.html (Primary key requirement); https://docs.percona.com/percona-xtradb-cluster/8.0/limitation.html (primary keys); https://docs.percona.com/percona-xtradb-cluster/8.4/wsrep-system-index.html (wsrep_certify_nonPK)

### strict_mode_non_innodb

- **area**: pxc_strict_mode
- **summary**: DML (INSERT/UPDATE/DELETE), CHECK, OPTIMIZE, REPAIR, ANALYZE, TRUNCATE and ALTER on non-transactional engines (MyISAM, MEMORY, CSV) are denied in ENFORCING/MASTER and warned in PERMISSIVE. Such tables are not replicated at all (wsrep_replicate_myisam defaults OFF), so data diverges between nodes.
- **versions affected**: 5.7, 8.0, 8.4
- **detection**: Variable wsrep_replicate_myisam; strict mode level; engine list from information_schema if available; processlist Info against tables of those engines. Error log: warning/error in text mentioning pxc_strict_mode and the storage engine. Also error 1105 'Percona-XtraDB-Cluster prohibits ...' style messages.
- **severity hint**: Silent inconsistency (when allowed) or application errors (when refused).
- **source**: https://docs.percona.com/percona-xtradb-cluster/8.0/strict-mode.html (Storage engine); https://docs.percona.com/percona-xtradb-cluster/8.0/limitation.html (Replication: InnoDB only)

### strict_mode_explicit_locks

- **area**: pxc_strict_mode
- **summary**: LOCK TABLES, GET_LOCK()/RELEASE_LOCK(), FLUSH TABLES ... WITH READ LOCK and SERIALIZABLE isolation are the explicit-locking set: denied in ENFORCING, warned in PERMISSIVE, allowed in MASTER/DISABLED. The locks are node-local, giving no cluster-wide mutual exclusion, and FTWRL on one node can stall appliers on it.
- **versions affected**: 5.7, 8.0, 8.4
- **detection**: Processlist Info regex (?i)^(LOCK TABLES|UNLOCK TABLES|FLUSH TABLES .*WITH READ LOCK|SELECT .*GET_LOCK\(|SELECT .*RELEASE_LOCK\(|SET .*TRANSACTION ISOLATION LEVEL SERIALIZABLE). States: 'Waiting for global read lock', 'Waiting for commit lock', 'User lock' (waiting on GET_LOCK), 'Waiting for table metadata lock'. Variable pxc_strict_mode. Slow log queries containing GET_LOCK. Backup tools run FTWRL (mysqldump --lock-all-tables/xtrabackup FTWRL) visible in Info.
- **severity hint**: Refused statements; with FTWRL, replication stalls on that node and flow control follows.
- **source**: https://docs.percona.com/percona-xtradb-cluster/8.0/strict-mode.html (Explicit table locking); https://docs.percona.com/percona-xtradb-cluster/8.0/limitation.html (LOCK TABLES, GET_LOCK unsupported)

### strict_mode_ctas

- **area**: pxc_strict_mode
- **summary**: CREATE TABLE ... AS SELECT is denied in ENFORCING (warned in PERMISSIVE) because it is not safely replicable. CTAS on temporary tables is allowed.
- **versions affected**: 5.7, 8.0, 8.4
- **detection**: Processlist/slow log Info regex (?i)^CREATE TABLE .* AS SELECT|^CREATE TABLE .* SELECT . Error log: warning/error citing pxc_strict_mode and CREATE TABLE AS SELECT.
- **severity hint**: Failed application deployments.
- **source**: https://docs.percona.com/percona-xtradb-cluster/8.0/strict-mode.html (CREATE TABLE ... AS SELECT)

### strict_mode_binlog_format

- **area**: pxc_strict_mode
- **summary**: binlog_format other than ROW is refused on PXC 8.0 at startup or runtime regardless of pxc_strict_mode; in 5.7 only ROW is supported and strict mode checks it. Statement/mixed logging breaks replication assumptions. The 8.4 strict-mode page does not repeat this.
- **versions affected**: 5.7 (check via strict mode), 8.0 (always refused), 8.4 (not documented in the strict-mode page; verify)
- **detection**: Variable binlog_format != 'ROW'. Error text: ER_WRONG_ARGUMENTS style error naming binlog_format and Galera. Error log at startup.
- **severity hint**: Startup failure or refused SET.
- **source**: https://docs.percona.com/percona-xtradb-cluster/8.0/strict-mode.html (Binary log format)

### strict_mode_log_output_table

- **area**: pxc_strict_mode
- **summary**: log_output set only to TABLE (general/slow log into mysql tables) is warned in PERMISSIVE and refused in ENFORCING/MASTER; the docs list the query log cannot be written to tables.
- **versions affected**: 5.7, 8.0, 8.4
- **detection**: Variable log_output = 'TABLE' (not containing FILE). Error log (startup): error citing pxc_strict_mode and log_output.
- **severity hint**: Startup refusal; non-replicated log writes.
- **source**: https://docs.percona.com/percona-xtradb-cluster/8.0/strict-mode.html (Log output); https://docs.percona.com/percona-xtradb-cluster/8.0/limitation.html (Query log cannot be directed to a table)

### strict_mode_autoinc_lock_mode

- **area**: pxc_strict_mode
- **summary**: innodb_autoinc_lock_mode must be 2 (interleaved); a different value logs a warning in PERMISSIVE and aborts startup in ENFORCING/MASTER, since consecutive/traditional locking is incompatible with wsrep auto-increment control.
- **versions affected**: 5.7, 8.0, 8.4
- **detection**: Variable innodb_autoinc_lock_mode != 2. Error log startup message citing pxc_strict_mode and innodb_autoinc_lock_mode.
- **severity hint**: Duplicate-key apply errors on multi-writer workloads.
- **source**: https://docs.percona.com/percona-xtradb-cluster/8.0/strict-mode.html (Auto-increment lock mode)


## Unsupported or limited features

### get_lock_and_table_locks_local

- **area**: Unsupported or limited features
- **summary**: GET_LOCK/RELEASE_LOCK and LOCK TABLES are not replicated: the lock exists only on the node that took it, so two nodes can both 'hold' the same named lock. Docs list them as unsupported; strict mode can refuse them.
- **versions affected**: 5.7, 8.0, 8.4
- **detection**: Processlist Info like SELECT GET_LOCK('...', n); State 'User lock' (waiting) in 8.0; State 'Waiting for table metadata lock' behind LOCK TABLES. Not detectable if locks are held and released between samples.
- **severity hint**: Race conditions and duplicate work in applications using advisory locks.
- **source**: https://docs.percona.com/percona-xtradb-cluster/8.0/limitation.html

### xa_unsupported

- **area**: Unsupported or limited features
- **summary**: XA transactions are not supported because they can be rolled back at commit time on certification failure. Percona's strict-mode checklist does not list XA; the docs only list it as a limitation.
- **versions affected**: 5.7, 8.0, 8.4
- **detection**: Processlist/slow log Info regex (?i)^XA (START|BEGIN|END|PREPARE|COMMIT|ROLLBACK|RECOVER). Error log: XA-related errors/assertions on commit with wsrep; MySQL error ER_XAER_RMFAIL / 1399 on PREPARE.
- **severity hint**: Rollbacks at commit; possible inconsistent prepared transactions.
- **source**: https://docs.percona.com/percona-xtradb-cluster/8.0/limitation.html (Transactions: XA)

### query_cache_unsupported

- **area**: Unsupported or limited features
- **summary**: In 5.7 the query cache is not compatible with the cluster (it must be disabled: query_cache_type=0 / query_cache_size=0); in 8.0/8.4 MySQL removed the query cache. The current Percona 5.7 and 8.0 limitation pages do not list it, so this rests on older docs and community knowledge.
- **versions affected**: 5.7 only
- **detection**: Variables query_cache_type != 0 or query_cache_size > 0 (5.7). Status Qcache_* counters non-zero. On 8.x: not applicable.
- **severity hint**: Stale reads, mutex contention on query cache.
- **source**: SECONDARY/OLD DOCS: not found on https://docs.percona.com/percona-xtradb-cluster/5.7/limitation.html or 8.0; refer to PXC 5.6-era documentation and Percona blog posts. Verify before using as a rule.

### auto_increment_control

- **area**: Unsupported or limited features
- **summary**: wsrep_auto_increment_control (default ON) sets auto_increment_increment to the cluster size and offset to the node index, giving non-overlapping ids and gaps; changing cluster size changes it. With OFF or manual overrides, multi-writer inserts conflict with duplicate keys.
- **versions affected**: 5.7, 8.0, 8.4
- **detection**: Variables wsrep_auto_increment_control, auto_increment_increment, auto_increment_offset, innodb_autoinc_lock_mode; wsrep_cluster_size. Rule: control ON implies increment == wsrep_cluster_size. Error: ERROR 1062 Duplicate entry ... in applier logs ('Event N Write_rows apply failed: 121').
- **severity hint**: Duplicate-key conflicts, id gaps (cosmetic).
- **source**: https://docs.percona.com/percona-xtradb-cluster/8.0/wsrep-system-index.html (wsrep_auto_increment_control)

### select_for_update_local

- **area**: Unsupported or limited features
- **summary**: InnoDB row locks taken by SELECT ... FOR UPDATE exist only on the local node. Other nodes can modify the same rows; the conflict is found at commit by certification (the later commit gets 1213) instead of by lock wait. Code that relies on pessimistic locking across nodes breaks.
- **versions affected**: all
- **detection**: Processlist Info regex (?i)FOR UPDATE|LOCK IN SHARE MODE with long Time in transactions; correlation with rising wsrep_local_cert_failures and 1213 errors. Not provable from one capture.
- **severity hint**: Lost-update style behaviour surfacing as commit-time deadlocks.
- **source**: SECONDARY: Galera certification-based replication documentation (https://galeracluster.com/library/documentation/certification-based-replication.html) and https://lists.openstack.org/pipermail/openstack-dev/2015-February/056365.html. Percona docs do not discuss it explicitly.

### sync_wait_latency

- **area**: Unsupported or limited features
- **summary**: wsrep_sync_wait (bitmask 0..7: 1 reads, 2 update/delete, 4 insert/replace; wsrep_causal_reads is the deprecated form of 1) makes a statement wait until the node has applied everything committed before it; this adds read latency proportional to the receive queue.
- **versions affected**: 5.7, 8.0, 8.4 (SET_VAR hint from 8.0.26-16)
- **detection**: Variable wsrep_sync_wait != 0 or wsrep_causal_reads = ON; processlist State of waiting statements shows as 'Waiting for causal ordering' / the statement stays with Time while wsrep_local_recv_queue > 0 (string not documented in Percona docs; verify in the capture). Slow log Query_time with Rows_examined small.
- **severity hint**: Latency on reads/writes under apply lag.
- **source**: https://docs.percona.com/percona-xtradb-cluster/8.0/wsrep-system-index.html (wsrep_sync_wait, wsrep_causal_reads)

### savepoint_rollback_replication_bug

- **area**: Unsupported or limited features
- **summary**: ROLLBACK TO SAVEPOINT historically replicated incorrectly (peers rolled back the whole transaction); fixed in later 5.7 releases, behaviour is not described in the current docs.
- **versions affected**: 5.7 (bug 1700593), later fixed; 8.0/8.4 not documented
- **detection**: Processlist/slow log Info regex (?i)^(SAVEPOINT|ROLLBACK TO( SAVEPOINT)?) . Not otherwise detectable; check version against the fixed release.
- **severity hint**: Data divergence between nodes on affected versions.
- **source**: SECONDARY: https://bugs.launchpad.net/bugs/1700593 (Percona XtraDB Cluster bug). Percona docs are silent.


## Node states, SST and IST

### donor_desynced_state

- **area**: Node states, SST and IST
- **summary**: A donor serving SST or IST goes to Donor/Desynced, stops applying (queue grows) and leaves flow control; with gcs.sync_donor=YES the whole cluster blocks if the donor is blocked. After the transfer it moves Joined then Synced.
- **versions affected**: 5.7, 8.0, 8.4
- **detection**: wsrep_local_state_comment = 'Donor/Desynced' (wsrep_local_state = 2). Error log: 'Shifting SYNCED -> DONOR/DESYNCED', 'Initiating SST/IST transfer on DONOR side', 'Shifting DONOR/DESYNCED -> JOINED', 'Member N (name) synced with group'. Variable gcs.sync_donor in wsrep_provider_options. Processlist on donor: xtrabackup/clone helper activity not visible; 'Waiting for backup lock' may appear for DDL.
- **severity hint**: Reduced capacity, higher load, writers blocked if sync_donor=YES.
- **source**: https://docs.percona.com/percona-xtradb-cluster/8.0/wsrep-status-index.html (wsrep_local_state_comment); https://docs.percona.com/percona-xtradb-cluster/8.0/state-snapshot-transfer.html (gcs.sync_donor)

### sst_blocks_donor

- **area**: Node states, SST and IST
- **summary**: xtrabackup-v2 SST uses backup locks (least blocking; DDL waits for the lock), the clone method copies files via the clone plugin. SST of a large dataset saturates donor IO, and SST fails while an NBO is running or when socket= is empty. 8.0 docs list only xtrabackup and clone (clone added to 8.4 defaults in 8.4.4).
- **versions affected**: 5.7 (xtrabackup-v2, rsync, mysqldump), 8.0 (xtrabackup-v2, clone), 8.4 (clone in default allowed methods from 8.4.4; docs inconsistent on 8.4.4-1 vs 8.4.4-4)
- **detection**: Variable wsrep_sst_method, wsrep_sst_allowed_methods, wsrep_sst_donor, socket empty in variables. Error log: 'WSREP_SST: [INFO] ...', 'WSREP_SST: [ERROR] ...', 'xtrabackup' or 'innobackupex' error lines; DDL in 'Waiting for backup lock'. Processlist on donor: long 'FLUSH TABLES WITH READ LOCK' for rsync-type methods.
- **severity hint**: Donor performance drop, SST failure, join retry loop.
- **source**: https://docs.percona.com/percona-xtradb-cluster/8.0/state-snapshot-transfer.html; https://docs.percona.com/percona-xtradb-cluster/8.4/wsrep-system-index.html (wsrep_sst_method, wsrep_sst_allowed_methods)

### gcache_too_small_sst_fallback

- **area**: Node states, SST and IST
- **summary**: A node that rejoins within the range held in the donor's gcache (gcache.size, default 128M) uses IST; if the gap exceeds the gcache it needs a full SST. Small gcache combined with a high write rate, or RSU/desync for long, makes SST unavoidable.
- **versions affected**: 5.7, 8.0, 8.4
- **detection**: wsrep_provider_options gcache.size (default 128M) vs rate of wsrep_replicated_bytes (+ wsrep_received_bytes) times expected node downtime. Error log: 'Failed to prepare for incremental state transfer', 'IST failed', 'receiving IST failed, node restart required', 'Requesting state transfer failed: -...' and 'State transfer ... failed' lines; 'SST' vs 'IST' chosen: 'Detected STATE_EXCHANGE / No IST: ... gap'.
- **severity hint**: Forced SST with donor load; join delays.
- **source**: https://docs.percona.com/percona-xtradb-cluster/8.0/wsrep-provider-index.html (gcache.size); https://docs.percona.com/percona-xtradb-cluster/8.0/state-snapshot-transfer.html (donor selection); error strings from galera replicator_str.cpp

### cluster_non_primary

- **area**: Node states, SST and IST
- **summary**: wsrep_cluster_status != Primary means the node lost quorum (network split, majority down). It accepts no queries (wsrep_ready=OFF, ERROR 1047 'WSREP has not yet prepared node for application use'). Even-sized clusters and wrong pc.weight are common causes.
- **versions affected**: 5.7, 8.0, 8.4
- **detection**: wsrep_cluster_status = 'non-Primary' or 'Disconnected'; wsrep_ready = OFF; wsrep_connected = OFF; wsrep_cluster_size lower than expected; wsrep_local_state_comment unusual. Error log: 'Quorum results:' with 'primary = no', 'view(view_id(NON_PRIM,...', 'New COMPONENT: primary = no', 'Flow-control'/'evs::proto' messages about suspected nodes, 'gcomm: connected'. Client ERROR 1047 (08S01).
- **severity hint**: Outage on the node; split-brain risk if pc.ignore_sb is used.
- **source**: https://docs.percona.com/percona-xtradb-cluster/8.0/wsrep-status-index.html (wsrep_cluster_status, wsrep_ready); https://docs.percona.com/percona-xtradb-cluster/8.0/monitoring.html; error strings from galera gcs_group.cpp

### cluster_size_two_nodes

- **area**: Node states, SST and IST
- **summary**: Fewer than three voting nodes cannot tolerate a failure without bootstrap; the docs require at least three nodes (an arbitrator counts).
- **versions affected**: all
- **detection**: wsrep_cluster_size = 2 (or even); wsrep_provider_options pc.weight.
- **severity hint**: No quorum after one failure.
- **source**: https://docs.percona.com/percona-xtradb-cluster/8.0/limitation.html (cluster design)

### evs_suspect_timeout_network

- **area**: Node states, SST and IST
- **summary**: Short evs.suspect_timeout (default PT5S) / evs.inactive_timeout (default PT15S) combined with network or IO stalls makes nodes evict each other and flap between Synced and Joining. Auto-eviction on flow control (gcs.fc_auto_evict_*) was added in 8.0.33-25.
- **versions affected**: 5.7, 8.0, 8.4; fc_auto_evict_* from 8.0.33-25
- **detection**: Variables in wsrep_provider_options evs.suspect_timeout, evs.inactive_timeout, gcs.fc_auto_evict_threshold; error log 'Quorum results', repeated 'Shifting JOINED -> SYNCED' / 'Shifting SYNCED -> ...'; wsrep_cluster_conf_id incrementing rapidly; wsrep_cluster_size changing.
- **severity hint**: Cluster reconfiguration storms, SSTs/ISTs.
- **source**: https://docs.percona.com/percona-xtradb-cluster/8.0/wsrep-provider-index.html


## Thread states in SHOW PROCESSLIST

### state_origin_commit_path

- **area**: Thread states in SHOW PROCESSLIST
- **summary**: On the node that runs the transaction, commit shows the replicate-and-certify path. 8.x strings: 'wsrep: replicating and certifying write set(N)' (N = -1 before replication) then 'wsrep: write set replicated and certified (N)' then 'wsrep: committing' / 'wsrep: preparing to commit write set(N)' for appliers; 5.7 used 'wsrep: initiating replication for write set (-1)', 'wsrep: write set replicated (N)', 'wsrep: pre-commit/certification passed (N)', 'innobase_commit_low (N)'. A pile of sessions here means certification or the group channel is stalled (flow control, network, large write sets). The string 'Waiting for certification' was not found in docs or source.
- **versions affected**: 5.7 and 8.0/8.4 differ (see summary)
- **detection**: State regex 8.x: ^wsrep: (replicating and certifying write set|write set replicated and certified|preparing to commit write set)\s?\(?-?\d*\)?$ ; 5.7: ^wsrep: (initiating replication for write set \(-?\d+\)|write set replicated \(\d+\)|pre-commit/certification passed \(\d+\))$. Count of sessions in these states / Time. The numeric suffix is the seqno (-1 before certification).
- **severity hint**: Indicator of flow control or cluster stall; commit latency.
- **source**: SECONDARY for 5.7: https://www.percona.com/blog/improved-wsrep-stages-and-related-instrumentation/ ; 8.x from source: https://github.com/percona/percona-xtradb-cluster/blob/8.0/sql/wsrep_trans_observer.h and sql/mysqld.cc stage definitions

### state_applier_threads

- **area**: Thread states in SHOW PROCESSLIST
- **summary**: Applier threads are system-user threads. Idle: 'wsrep applier idle'; after commit 'wsrep applier committed'. While running: 'wsrep: applying write set', 'wsrep: updating rows', 'wsrep: deleting rows', 'wsrep: writing rows', 'wsrep: committing write set', 'wsrep: committed write set', 'wsrep: rolling back'/'wsrep: rolled back'. 5.7 used 'wsrep: applying write-set (N)' and 'wsrep: committing write set (N)'. An applier with a large Time in apply/commit is the cause of queue growth.
- **versions affected**: 5.7: seqno-suffixed 'wsrep: ...(N)'; 8.0/8.4: also shown without seqno via PSI stage; 'wsrep applier idle' string stable
- **detection**: User='system user' rows: State regex ^wsrep( applier (idle|committed)|: (applying write.set|updating rows|deleting rows|writing rows|committing write set|committed write set|rolling back|rolled back))( \(\d+\))?$ ; Time > 5 s on an applier and recv_queue growing.
- **severity hint**: Slow applier => flow control.
- **source**: Source: https://github.com/percona/percona-xtradb-cluster/blob/8.0/sql/wsrep_high_priority_service.cc and mysqld.cc; SECONDARY 5.7: https://www.percona.com/blog/improved-wsrep-stages-and-related-instrumentation/ ; the performance schema docs list stage/wsrep/* instruments: https://docs.percona.com/percona-xtradb-cluster/8.0/performance-schema-instrumentation.html

### state_aborter_rollbacker

- **area**: Thread states in SHOW PROCESSLIST
- **summary**: The rollback/aborter thread executes BF aborts: 'wsrep aborter idle' / 'wsrep aborter active' (also the PSI stages 'wsrep: aborter idle/active', 'wsrep: in rollback thread'). It is idle in healthy clusters.
- **versions affected**: 5.7 (rollbacker: 'wsrep aborted transaction'), 8.0/8.4 ('wsrep aborter idle|active')
- **detection**: State regex ^wsrep (aborter (idle|active)|aborted transaction)$ ; frequent 'active' across several samples = BF abort storm. Often paired with wsrep_local_bf_aborts delta.
- **severity hint**: Conflict storm indicator.
- **source**: Source: https://github.com/percona/percona-xtradb-cluster/blob/8.0/sql/wsrep_thd.cc ; docs performance-schema page shows the PSI stages: https://docs.percona.com/percona-xtradb-cluster/8.0/performance-schema-instrumentation.html


## Error log patterns

### log_apply_failure_inconsistency

- **area**: Error log patterns
- **summary**: When an applier cannot apply a replicated event (missing table/column, duplicate key, FK violation) the node logs the event and typically leaves the cluster (inconsistency vote/abort) and needs an SST.
- **versions affected**: 5.7, 8.0, 8.4
- **detection**: Error log regex: Event \d+ \w+ apply failed: \d+, seqno \d+; 'Inconsistent'/'inconsistency'; 'Failed to apply'; 'Node consistency compromized'; 'Aborting' followed by shutdown; 'WSREP: ... isn't compatible'.
- **severity hint**: Node ejection, forced SST.
- **source**: Source: https://github.com/percona/percona-xtradb-cluster/blob/8.0/sql/wsrep_applier.cc (message 'Event %d %s apply failed: %d, seqno %lld'); consistency messages from Galera (verify per version).

### log_flow_control_not_logged

- **area**: Error log patterns
- **summary**: Flow control is not logged in the error log in production builds; the Galera provider only emits FC_STOP/FC_CONT at debug level (gcs.fc_debug=N logs periodic stats). It must be detected from counters.
- **versions affected**: 5.7, 8.0, 8.4
- **detection**: Not detectable from the error log (except after setting wsrep_provider_options gcs.fc_debug > 0: 'FC' stats lines). Use wsrep_flow_control_* counters instead.
- **severity hint**: n/a
- **source**: Source: https://github.com/percona/galera gcs.cpp (gu_debug('SENDING FC_STOP...')); gcs.fc_debug in provider options

### log_non_primary_and_view_changes

- **area**: Error log patterns
- **summary**: Quorum/view change messages in the error log reveal splits: 'Quorum results:', 'New COMPONENT:', 'view(view_id(PRIM|NON_PRIM, ...)', 'Shifting X -> Y'. They give the timeline of node state transitions.
- **versions affected**: 5.7, 8.0, 8.4
- **detection**: Error log patterns: ^.*WSREP: Shifting (\w+(/\w+)?) -> (\w+(/\w+)?) \(TO: -?\d+\); Quorum results:; view\(view_id\((PRIM|NON_PRIM); State transfer (to|from) .* (complete|failed); Requesting state transfer (failed|: success)'. 'Shifting CLOSED -> OPEN' and 'Shifting OPEN -> PRIMARY' at startup.
- **severity hint**: Timeline for outage analysis.
- **source**: Source: Galera gcs.cpp/gcs_group.cpp (https://github.com/percona/galera). Not documented in Percona docs.
