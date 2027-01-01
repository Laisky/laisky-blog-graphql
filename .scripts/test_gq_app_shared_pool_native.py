#!/usr/bin/env python3
"""Local qualification-only shared gq_app synthetic fixture."""
import datetime, os, subprocess, tempfile, time, uuid
import test_upload_metadata_native as common
OWNER='goose-gq-app-shared-'+uuid.uuid4().hex[:10]
common.OWNER=OWNER
common.MONGO=OWNER+'-mongo'
common.PG=OWNER+'-pg'
MONGO,PG=common.MONGO,common.PG
run=common.run
def clean(name):
    p=subprocess.run(["docker","inspect","--format",'{{index .Config.Labels "codex.owner"}}',name],capture_output=True,text=True,timeout=10)
    if p.returncode==0 and p.stdout.strip()==OWNER:subprocess.run(["docker","rm","-fv",name],capture_output=True,timeout=20)
def main():
    try:
        run(["docker","run","--pull","never","-d","--name",MONGO,"--label","codex.owner="+OWNER,"--cpus","1","--memory","768m","-p","127.0.0.1::27017","-e","MONGO_INITDB_ROOT_USERNAME=fixture_root","-e","MONGO_INITDB_ROOT_PASSWORD=fixture-root-password",common.MONGO_IMAGE],stdout=subprocess.DEVNULL)
        run(["docker","run","--pull","never","-d","--name",PG,"--label","codex.owner="+OWNER,"--cpus","1","--memory","768m","-p","127.0.0.1::5432","-e","POSTGRES_USER=fixture","-e","POSTGRES_PASSWORD=fixture-pg-password","-e","POSTGRES_DB=fixture",common.PG_IMAGE],stdout=subprocess.DEVNULL)
        ma=run(["docker","port",MONGO,"27017/tcp"],capture_output=True,text=True).stdout.strip()
        pa=run(["docker","port",PG,"5432/tcp"],capture_output=True,text=True).stdout.strip()
        assert ma.startswith("127.0.0.1:") and pa.startswith("127.0.0.1:")
        mongosh=["docker","exec",MONGO,"mongosh","--quiet","--username","fixture_root","--password","fixture-root-password","--authenticationDatabase","admin","--eval"]
        for _ in range(60):
            if subprocess.run(mongosh+["db.runCommand({ping:1})"],capture_output=True,timeout=5).returncode==0 and subprocess.run(["docker","exec",PG,"pg_isready","-h","127.0.0.1","-U","fixture","-d","fixture"],capture_output=True,timeout=5).returncode==0:break
            time.sleep(1)
        else:raise RuntimeError("owned native fixture readiness failed")
        run(mongosh+["const u=db.getSiblingDB('upload_fixture');u.upload_files.insertMany([{file_id:'same',file_size:7,telegram_uid:NumberLong('123'),created_at:new Date(7)},{file_id:'same',file_size:8,telegram_uid:NumberLong('123'),created_at:new Date(9),unknown:'synthetic'}]);const d=db.getSiblingDB('monitor_fixture');d.alert_types.insertOne({name:'synthetic',push_token:'synthetic-token',join_key:'abcdef',created_at:new Date(7),modified_at:new Date(9)});d.alert_types.createIndex({name:1},{unique:true});const a=d.alert_types.findOne()._id;const id=d.users.insertOne({name:'user',uid:NumberLong('123'),created_at:new Date(1),modified_at:new Date(2)}).insertedId;d.user_alert_relations.insertOne({user_id:id,alert_id:a,created_at:new Date(1),modified_at:new Date(2)});d.user_alert_relations.createIndex({alert_id:1});"],stdout=subprocess.DEVNULL)
        base={k:v for k,v in os.environ.items() if not k.startswith(("OP_","VPS_OP_","GQ_UPLOAD_METADATA_","GQ_MONITOR_","GQ_APP_SHARED_"))}
        mongo="mongodb://fixture_root:fixture-root-password@"+ma+"/?authSource=admin"
        with tempfile.TemporaryDirectory() as td:
            upload=td+"/upload";monitor=td+"/monitor"
            run(["go","build","-o",upload,"./cmd/upload-metadata-migration"],env=base)
            run(["go","build","-o",monitor,"./cmd/monitor-migration"],env=base)
            importer,runtime=common.roles("fixture",pa,upload,base)
            schema=f"postgres://fixture_schema:fixture_schema-fixture-password@{pa}/fixture?sslmode=disable"
            run([monitor,"prepare"],env=dict(base,GQ_MONITOR_MIGRATION_PG_DSN=schema))
            common.sql("fixture_schema","fixture", """GRANT USAGE ON SCHEMA monitor TO fixture_import,fixture_runtime;
GRANT SELECT,INSERT ON monitor.alert_types,monitor.users,monitor.user_alert_relations,monitor.migration_seal TO fixture_import;
GRANT USAGE ON ALL SEQUENCES IN SCHEMA monitor TO fixture_import,fixture_runtime;
GRANT SELECT,INSERT ON monitor.alert_types,monitor.users,monitor.user_alert_relations TO fixture_runtime;
GRANT UPDATE(push_token,join_key,modified_at,payload_bson) ON monitor.alert_types TO fixture_runtime;
GRANT DELETE ON monitor.user_alert_relations TO fixture_runtime;
GRANT SELECT(singleton,schema_version,source_db) ON monitor.migration_seal TO fixture_runtime;""")
            uenv=dict(base,GQ_UPLOAD_METADATA_MIGRATION_PG_DSN=importer,GQ_UPLOAD_METADATA_MIGRATION_MONGO_URI=mongo)
            menv=dict(base,GQ_MONITOR_MIGRATION_PG_DSN=importer,GQ_MONITOR_MIGRATION_MONGO_URI=mongo)
            deadline=(datetime.datetime.now(datetime.timezone.utc)+datetime.timedelta(minutes=2)).isoformat()
            for binary,db,env in [(upload,"upload_fixture",uenv),(monitor,"monitor_fixture",menv)]:
                for op in ("import","import","verify"):run([binary,op,"--source-db",db,"--quiesced-until",deadline],env=env)
            assert common.sql("fixture","fixture","SELECT source_count FROM uploads.files_migration_seal")=="2"
            assert common.sql("fixture","fixture","SELECT source_count FROM monitor.migration_seal")=="3"
            for statement in ["SELECT payload_bson FROM uploads.files","DELETE FROM uploads.files","UPDATE uploads.files_migration_seal SET source_db='wrong'","UPDATE monitor.migration_seal SET source_db='wrong'","CREATE TABLE monitor.forbidden(n int)"]:
                common.sql("fixture_runtime","fixture","BEGIN; "+statement+"; ROLLBACK;",deny=True)
            run(["go","test","-count=1","-timeout","2m","./cmd","-run","^TestNativeGQAppSharedPool$","-v"],env=dict(base,GQ_APP_SHARED_TEST_OWNED="yes",GQ_APP_SHARED_TEST_DSN=runtime))
            assert common.sql("fixture","fixture","SELECT count(*) FROM uploads.files")=="4"
            assert common.sql("fixture","fixture","SELECT count(*) FROM monitor.alert_types")=="2"
            assert common.sql("fixture","fixture","SELECT source_count FROM uploads.files_migration_seal")=="2"
            assert common.sql("fixture","fixture","SELECT source_count FROM monitor.migration_seal")=="3"
            counts=run(mongosh+["print(db.getSiblingDB('upload_fixture').upload_files.countDocuments({})+'|'+db.getSiblingDB('monitor_fixture').alert_types.countDocuments({}))"],capture_output=True,text=True).stdout.strip()
            assert counts=="2|1"
            print("shared gq_app: both initial seals unchanged; independent runtime append/monitor create; Mongo sources unchanged; five ACL denials")
    finally:
        clean(MONGO);clean(PG)
if __name__=="__main__":main()
