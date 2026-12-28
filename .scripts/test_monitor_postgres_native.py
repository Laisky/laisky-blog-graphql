#!/usr/bin/env python3
"""Owned synthetic native monitor contract; no actual production data or secrets."""
import test_upload_metadata_native as common
import os, time, subprocess, tempfile, datetime
from uuid import uuid4
common.OWNER='monitor-fixture-'+uuid4().hex[:10]
common.MONGO=common.OWNER+'-mongo'; common.PG=common.OWNER+'-pg'
MONGO,PG=common.MONGO,common.PG
run=common.run
try:
    run(["docker","run","-d","--name",MONGO,"-p","127.0.0.1::27017","-e","MONGO_INITDB_ROOT_USERNAME=fixture_root","-e","MONGO_INITDB_ROOT_PASSWORD=fixture-root-password",common.MONGO_IMAGE],stdout=subprocess.DEVNULL)
    run(["docker","run","-d","--name",PG,"-p","127.0.0.1::5432","-e","POSTGRES_USER=fixture","-e","POSTGRES_PASSWORD=fixture-pg-password","-e","POSTGRES_DB=fixture",common.PG_IMAGE],stdout=subprocess.DEVNULL)
    ma=run(["docker","port",MONGO,"27017/tcp"],capture_output=True,text=True).stdout.strip()
    pa=run(["docker","port",PG,"5432/tcp"],capture_output=True,text=True).stdout.strip()
    for _ in range(60):
        if subprocess.run(["docker","exec",MONGO,"mongosh","--quiet","--username","fixture_root","--password","fixture-root-password","--authenticationDatabase","admin","--eval","db.runCommand({ping:1})"],capture_output=True,timeout=5).returncode==0 and subprocess.run(["docker","exec",PG,"pg_isready","-h","127.0.0.1","-U","fixture","-d","fixture"],capture_output=True,timeout=5).returncode==0:
            break
        time.sleep(1)
    else: raise RuntimeError("native fixture not ready")
    common.sql("fixture","postgres","CREATE ROLE fixture_owner NOLOGIN NOINHERIT;"+"".join(f"CREATE ROLE {r} LOGIN NOINHERIT PASSWORD '{r}-fixture-password';" for r in ["fixture_schema","fixture_import","fixture_runtime"])+"""
GRANT fixture_owner TO fixture_schema WITH INHERIT FALSE,SET TRUE;
ALTER DATABASE fixture OWNER TO fixture_owner;
REVOKE CONNECT,TEMP ON DATABASE fixture FROM PUBLIC;
GRANT CONNECT ON DATABASE fixture TO fixture_schema,fixture_import,fixture_runtime;
ALTER ROLE fixture_schema IN DATABASE fixture SET role TO fixture_owner;
""")
    common.sql("fixture","fixture","REVOKE ALL ON SCHEMA public FROM PUBLIC;")
    def dsn(r): return f"postgres://{r}:{r}-fixture-password@{pa}/fixture?sslmode=disable"
    base={k:v for k,v in os.environ.items() if not k.startswith(("OP_","VPS_OP_","GQ_MONITOR_"))}
    env=dict(base,GQ_MONITOR_TEST_FIXTURE="owned-synthetic",GQ_MONITOR_TEST_MONGO=ma,GQ_MONITOR_TEST_ADMIN_DSN="postgres://fixture:fixture-pg-password@"+pa+"/fixture?sslmode=disable",GQ_MONITOR_TEST_SCHEMA_DSN=dsn("fixture_schema"),GQ_MONITOR_TEST_IMPORT_DSN=dsn("fixture_import"),GQ_MONITOR_TEST_RUNTIME_DSN=dsn("fixture_runtime"))
    run(["go","test","-race","-count=1","-v","./internal/web/telegram/dao","-run","^TestNativeMonitorPostgresAuthority$"],env=env)
    common.sql("fixture","postgres","CREATE DATABASE journal_fixture OWNER fixture_owner;REVOKE CONNECT,TEMP ON DATABASE journal_fixture FROM PUBLIC;GRANT CONNECT ON DATABASE journal_fixture TO fixture_schema,fixture_import,fixture_runtime;ALTER ROLE fixture_schema IN DATABASE journal_fixture SET role TO fixture_owner;")
    common.sql("fixture","journal_fixture","REVOKE ALL ON SCHEMA public FROM PUBLIC;")
    env.update(ALERT_TEST_POSTGRES_DSN="postgres://fixture:fixture-pg-password@"+pa+"/journal_fixture?sslmode=disable",MONGO_QUERY_TEST_URI="mongodb://fixture_root:fixture-root-password@"+ma+"/?authSource=admin",GQ_MONITOR_TEST_JOURNAL_SCHEMA_DSN=dsn("fixture_schema").replace("/fixture?","/journal_fixture?"),GQ_MONITOR_TEST_JOURNAL_IMPORT_DSN=dsn("fixture_import").replace("/fixture?","/journal_fixture?"),GQ_MONITOR_TEST_JOURNAL_RUNTIME_DSN=dsn("fixture_runtime").replace("/fixture?","/journal_fixture?"))
    subprocess.run(["go","test","-race","-count=1","-timeout","3m","-v","./internal/web","-run","^TestPostgresScopedAlertJournalSelectedMonitor$"],env=env,check=True,timeout=720)
    # Second independent synthetic CLI source and DB. Prepare owner is separate
    # from the restricted importer, and runtime is not used by migration.
    common.sql("fixture","postgres","CREATE DATABASE monitor_cli_fixture OWNER fixture_owner;REVOKE CONNECT,TEMP ON DATABASE monitor_cli_fixture FROM PUBLIC;GRANT CONNECT ON DATABASE monitor_cli_fixture TO fixture_schema,fixture_import,fixture_runtime;ALTER ROLE fixture_schema IN DATABASE monitor_cli_fixture SET role TO fixture_owner;")
    common.sql("fixture","monitor_cli_fixture","REVOKE ALL ON SCHEMA public FROM PUBLIC;")
    run(["docker","exec",MONGO,"mongosh","--quiet","--username","fixture_root","--password","fixture-root-password","--authenticationDatabase","admin","--eval",
         "const d=db.getSiblingDB('monitor_cli_fixture');d.alert_types.insertOne({name:'synthetic',push_token:'synthetic-token',join_key:'abcdef',created_at:new Date(7),modified_at:new Date(9)});d.alert_types.createIndex({name:1},{unique:true});const u=d.users.insertOne({name:'user',uid:NumberLong('123'),created_at:new Date(1),modified_at:new Date(2)}).insertedId;const a=d.alert_types.findOne()._id;d.user_alert_relations.insertOne({user_id:u,alert_id:a,created_at:new Date(1),modified_at:new Date(2)});d.user_alert_relations.createIndex({alert_id:1});"],stdout=subprocess.DEVNULL)
    def cli_dsn(r):return dsn(r).replace("/fixture?","/monitor_cli_fixture?")
    with tempfile.TemporaryDirectory() as tmp:
        binary=tmp+"/monitor-migration"
        run(["go","build","-o",binary,"./cmd/monitor-migration"],env=base)
        env_cli=dict(base,GQ_MONITOR_MIGRATION_PG_DSN=cli_dsn("fixture_schema"))
        run([binary,"prepare"],env=env_cli)
        common.sql("fixture_schema","monitor_cli_fixture",
            "GRANT USAGE ON SCHEMA monitor TO fixture_import; GRANT SELECT,INSERT ON monitor.alert_types,monitor.users,monitor.user_alert_relations,monitor.migration_seal TO fixture_import; GRANT USAGE ON ALL SEQUENCES IN SCHEMA monitor TO fixture_import;")
        env_cli=dict(base,GQ_MONITOR_MIGRATION_PG_DSN=cli_dsn("fixture_import"),GQ_MONITOR_MIGRATION_MONGO_URI="mongodb://fixture_root:fixture-root-password@"+ma+"/?authSource=admin")
        bad=subprocess.run([binary,"import","--source-db","monitor_cli_fixture"],env=env_cli,capture_output=True,timeout=20)
        if bad.returncode==0 or b"bounded writer freeze" not in bad.stderr:raise RuntimeError("missing freeze refusal")
        deadline=(datetime.datetime.now(datetime.timezone.utc)+datetime.timedelta(minutes=2)).isoformat()
        for op in ("import","import","verify"):
            run([binary,op,"--source-db","monitor_cli_fixture","--quiesced-until",deadline],env=env_cli)
        if common.sql("fixture","monitor_cli_fixture","SELECT source_count FROM monitor.migration_seal")!="3":
            raise RuntimeError("CLI count mismatch")


finally:
    for name in [MONGO,PG]:subprocess.run(["docker","rm","-fv",name],capture_output=True,timeout=20)
