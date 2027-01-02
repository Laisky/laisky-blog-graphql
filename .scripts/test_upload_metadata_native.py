#!/usr/bin/env python3
"""Owned native synthetic upload receipt migration; no external billing/network."""
import datetime
import os
import subprocess
import tempfile
import time
import uuid

OWNER = "upload-metadata-" + uuid.uuid4().hex[:10]
MONGO, PG = OWNER + "-mongo", OWNER + "-pg"
MONGO_IMAGE = "mongo:6.0.28@sha256:8b6d8f5bbedb25cb73517b65cf99f13aeb75ad5b157a56c479287a840bbad3ac"
PG_IMAGE = "postgres:17@sha256:2c8b5bd9fc09bfde001dd6a6f7cd19294a20be098d555b64c945a1de8a233a49"


def run(args, **kw):
    return subprocess.run(args, check=True, timeout=480, **kw)


def sql(role, database, text, deny=False):
    password = "fixture-pg-password" if role == "fixture" else role + "-fixture-password"
    result = subprocess.run(
        ["docker", "exec", "-i", "-e", "PGPASSWORD=" + password, PG,
         "psql", "-h", "127.0.0.1", "-XqAt", "-v", "ON_ERROR_STOP=1", "-v",
         "VERBOSITY=verbose", "-U", role, "-d", database],
        input=text, text=True, capture_output=True, timeout=20)
    if deny:
        if result.returncode == 0 or ("42501" not in result.stderr and "permission denied for database" not in result.stderr):
            raise RuntimeError("expected PostgreSQL privilege denial")
    elif result.returncode:
        raise RuntimeError("synthetic PostgreSQL query failed: " + result.stderr)
    return result.stdout.strip()


def roles(database, address, binary, environment):
    owner, schema, importer, runtime = [database + "_" + x for x in ("owner", "schema", "import", "runtime")]
    logins = [schema, importer, runtime]
    sql("fixture", "postgres", f"CREATE ROLE {owner} NOLOGIN NOINHERIT;" + "".join(
        f"CREATE ROLE {r} LOGIN NOINHERIT PASSWORD '{r}-fixture-password';" for r in logins) +
        f"""GRANT {owner} TO {schema} WITH INHERIT FALSE,SET TRUE;
ALTER DATABASE {database} OWNER TO {owner};
REVOKE CONNECT,TEMP ON DATABASE {database} FROM PUBLIC;
GRANT CONNECT ON DATABASE {database} TO {','.join(logins)};
ALTER ROLE {schema} IN DATABASE {database} SET role TO {owner};
CREATE DATABASE {database}_outside;
REVOKE CONNECT,TEMP ON DATABASE {database}_outside FROM PUBLIC;""")
    sql("fixture", database, f"""REVOKE ALL ON SCHEMA public FROM PUBLIC;
ALTER DEFAULT PRIVILEGES FOR ROLE {owner} REVOKE EXECUTE ON FUNCTIONS FROM PUBLIC;
ALTER DEFAULT PRIVILEGES FOR ROLE {owner} REVOKE USAGE ON TYPES FROM PUBLIC;""")
    def dsn(role):
        return f"postgres://{role}:{role}-fixture-password@{address}/{database}?sslmode=disable"
    run([binary, "prepare"], env=dict(environment, GQ_UPLOAD_METADATA_MIGRATION_PG_DSN=dsn(schema)))
    sql(schema, database, f"""GRANT USAGE ON SCHEMA uploads TO {importer},{runtime};
GRANT SELECT,INSERT ON uploads.files,uploads.files_migration_seal TO {importer};
GRANT INSERT(object_id,created_at,file_id,file_size,telegram_uid,payload_bson) ON uploads.files TO {runtime};
GRANT SELECT(singleton,schema_version,source_db) ON uploads.files_migration_seal TO {runtime};""")
    if sql("fixture", database, f"SELECT count(*) FROM pg_tables WHERE schemaname='uploads' AND tableowner='{owner}'") != "2":
        raise RuntimeError("schema owner mismatch")
    for role in [runtime, importer]:
        identity=sql(role,database,"SELECT current_user,rolsuper,rolcreatedb,rolcreaterole,rolbypassrls FROM pg_roles WHERE rolname=current_user")
        if identity != role+"|f|f|f|f":raise RuntimeError("non-owner role qualification failed")
        for statement in [
                "CREATE SCHEMA forbidden", "CREATE TEMP TABLE forbidden(n int)",
                "CREATE TABLE uploads.forbidden(n int)", "ALTER TABLE uploads.files ADD COLUMN forbidden int",
                "DELETE FROM uploads.files", "TRUNCATE uploads.files", "UPDATE uploads.files SET file_size=0",
                "UPDATE uploads.files_migration_seal SET source_db='other'", f"SET ROLE {owner}",
        ]:
            sql(role,database,"BEGIN; "+statement+"; ROLLBACK;",deny=True)
        sql(role,database+"_outside","SELECT 1",deny=True)
    for statement in ["SELECT payload_bson FROM uploads.files","SELECT source_sha256 FROM uploads.files_migration_seal",
                      "DELETE FROM uploads.files_migration_seal","INSERT INTO uploads.files_migration_seal(schema_version,source_db,source_count,source_sha256) VALUES(1,'fixture',0,decode(repeat('00',32),'hex'))"]:
        sql(runtime,database,"BEGIN; "+statement+"; ROLLBACK;",deny=True)
    return dsn(importer), dsn(runtime)


def main():
    try:
        run(["docker","run","-d","--name",MONGO,"-p","127.0.0.1::27017",
             "-e","MONGO_INITDB_ROOT_USERNAME=fixture_root","-e","MONGO_INITDB_ROOT_PASSWORD=fixture-root-password",MONGO_IMAGE],stdout=subprocess.DEVNULL)
        run(["docker","run","-d","--name",PG,"-p","127.0.0.1::5432","-e","POSTGRES_USER=fixture",
             "-e","POSTGRES_PASSWORD=fixture-pg-password","-e","POSTGRES_DB=fixture",PG_IMAGE],stdout=subprocess.DEVNULL)
        ma=run(["docker","port",MONGO,"27017/tcp"],capture_output=True,text=True).stdout.strip()
        pa=run(["docker","port",PG,"5432/tcp"],capture_output=True,text=True).stdout.strip()
        for _ in range(60):
            if subprocess.run(["docker","exec",MONGO,"mongosh","--quiet","--username","fixture_root","--password","fixture-root-password","--authenticationDatabase","admin","--eval","db.runCommand({ping:1})"],capture_output=True,timeout=5).returncode==0 and subprocess.run(["docker","exec",PG,"pg_isready","-h","127.0.0.1","-U","fixture","-d","fixture"],capture_output=True,timeout=5).returncode==0:
                break
            time.sleep(1)
        else:
            raise RuntimeError("native fixture not ready")
        base={k:v for k,v in os.environ.items() if not k.startswith(("OP_","VPS_OP_","GQ_UPLOAD_METADATA_"))}
        with tempfile.TemporaryDirectory() as tmp:
            binary=tmp+"/upload-metadata-migration"
            run(["go","build","-o",binary,"./cmd/upload-metadata-migration"],env=base)
            importer,runtime=roles("fixture",pa,binary,base)
            env=dict(base,GQ_UPLOAD_METADATA_TEST_FIXTURE="owned-synthetic",GQ_UPLOAD_METADATA_TEST_MONGO=ma,
                     GQ_UPLOAD_METADATA_TEST_ADMIN_PG_DSN="postgres://fixture:fixture-pg-password@"+pa+"/fixture?sslmode=disable",
                     GQ_UPLOAD_METADATA_TEST_IMPORT_PG_DSN=importer,GQ_UPLOAD_METADATA_TEST_RUNTIME_PG_DSN=runtime)
            run(["go","test","-race","-count=1","-v","./internal/web/telegram/dao","-run","^TestNativeUploadMetadataAuthority$"],env=env)
            # Independently exercise the actual CLI with another synthetic namespace.
            run(["docker","exec",MONGO,"mongosh","--quiet","--username","fixture_root","--password","fixture-root-password","--authenticationDatabase","admin","--eval",
                 "const d=db.getSiblingDB('cli_fixture');d.upload_files.insertMany([{file_id:'same',file_size:7,telegram_uid:NumberLong('123'),created_at:new Date(7)},{file_id:'same',file_size:8,telegram_uid:NumberLong('123'),created_at:new Date(9),unknown:'synthetic'}])"],stdout=subprocess.DEVNULL)
            run(["docker","exec",PG,"createdb","-U","fixture","cli_fixture"])
            importer,_=roles("cli_fixture",pa,binary,base)
            env=dict(base,GQ_UPLOAD_METADATA_MIGRATION_PG_DSN=importer,
                     GQ_UPLOAD_METADATA_MIGRATION_MONGO_URI="mongodb://fixture_root:fixture-root-password@"+ma+"/?authSource=admin")
            for args,expected in [(["prepare"],b"prepare upload metadata schema failed"),
                                  (["verify","--source-db","cli_fixture"],b"parity mismatch"),
                                  (["import","--source-db","cli_fixture"],b"bounded writer freeze")]:
                result=subprocess.run([binary]+args,env=env,capture_output=True,timeout=20)
                if result.returncode==0 or expected not in result.stderr:
                    raise RuntimeError("expected CLI refusal")
            deadline=(datetime.datetime.now(datetime.timezone.utc)+datetime.timedelta(minutes=2)).isoformat()
            for _ in range(2):
                run([binary,"import","--source-db","cli_fixture","--quiesced-until",deadline],env=env)
            run([binary,"verify","--source-db","cli_fixture"],env=env)
            if sql("fixture","cli_fixture","SELECT source_count FROM uploads.files_migration_seal")!="2":
                raise RuntimeError("CLI count mismatch")
    finally:
        for name in (MONGO,PG):
            subprocess.run(["docker","rm","-fv",name],capture_output=True,timeout=20)


if __name__=="__main__":
    main()
