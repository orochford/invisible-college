#!/usr/bin/env bash
# Trim the EDB Windows Postgres bundle (postgres.yml's pgsql-windows-amd64) to what Invisible College runs:
# postgres, initdb, pg_ctl, psql, pg_dump, pg_restore, pg_isready and pgvector. Run by package.yml on the
# assembled bundle: trim-pgsql.sh BUNDLE/pgsql
#
# What the programs load (objdump -p, transitively): libpq, libintl-9 -> libiconv-2, icuuc67/icuin67 -> icudt67,
# libssl-3/libcrypto-3, zlib1, liblz4, libzstd, libxml2. Everything else in bin/ is for ECPG (libecpg*,
# libpgtypes), contrib xml2 (libxslt), ICU's io and tool libraries, or nothing we run (libcurl). In lib/: the test
# and sample modules, the procedural languages whose interpreters we don't ship (Perl, Python, Tcl) and their
# transforms, EDB's debugger and system_stats, pgxml (needs libxslt), and copies of client DLLs that bin/ has.
# share/locale holds the server's message translations (22 MB); the macOS and Linux builds have none either.
set -euo pipefail
PG=${1:?usage: trim-pgsql.sh PGSQL_DIR}
cd "$PG"
before=$(du -sk . | cut -f1)
rm -f bin/icuio67.dll bin/icutu67.dll bin/libcurl.dll bin/libecpg.dll bin/libecpg_compat.dll bin/libpgtypes.dll bin/libxslt.dll
rm -f lib/libecpg.dll lib/libecpg_compat.dll lib/libpgtypes.dll lib/libpq.dll
rm -f lib/test_*.dll lib/regress.dll lib/dummy_*.dll lib/plsample.dll lib/delay_execution.dll lib/spgist_name_ops.dll \
  lib/plperl.dll lib/plpython3.dll lib/pltcl.dll lib/*_plperl.dll lib/*_plpython3.dll \
  lib/plugin_debugger.dll lib/system_stats.dll lib/pgxml.dll lib/ldap_password_func.dll lib/ssl_passphrase_func.dll \
  lib/basebackup_to_shell.dll
rm -rf share/locale
# what must stay
for f in bin/postgres.exe bin/initdb.exe bin/pg_ctl.exe bin/psql.exe bin/pg_dump.exe bin/pg_restore.exe bin/pg_isready.exe \
  bin/libpq.dll bin/libintl-9.dll bin/libiconv-2.dll bin/icuuc67.dll bin/icuin67.dll bin/icudt67.dll \
  bin/libssl-3-x64.dll bin/libcrypto-3-x64.dll bin/zlib1.dll bin/liblz4.dll bin/libzstd.dll bin/libxml2.dll \
  lib/vector.dll lib/plpgsql.dll lib/dict_snowball.dll lib/libpqwalreceiver.dll lib/pgoutput.dll lib/utf8_and_win.dll; do
  [ -f "$f" ] || { echo "trim-pgsql: $f is missing" >&2; exit 1; }
done
after=$(du -sk . | cut -f1)
echo "trimmed for Invisible College (packaging/windows/trim-pgsql.sh): ECPG, libcurl, libxslt, ICU io/tools, test and sample modules, PL/Perl, PL/Python, PL/Tcl, EDB debugger and system_stats, share/locale; $((before / 1024)) MB -> $((after / 1024)) MB" >> BUILDINFO.txt
tail -1 BUILDINFO.txt
