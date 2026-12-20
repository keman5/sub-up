#!/usr/bin/env python3
import json, os, sqlite3, subprocess, tempfile
from pathlib import Path

with tempfile.TemporaryDirectory(prefix='vmi-return-audit-') as tmp:
    dbs = {}
    for host in ('tyvi', 'vmi'):
        # Stream an online SQLite backup; never expose account fields in the report.
        remote = "set -eu; umask 077; d=$(mktemp -d); trap 'sudo -n rm -rf \"$d\"' EXIT; sudo -n python3 -c 'import sqlite3,sys; sqlite3.connect(\"file:/etc/x-ui/x-ui.db?mode=ro\",uri=True).backup(sqlite3.connect(sys.argv[1]))' \"$d/db\"; sudo -n cat \"$d/db\""
        path = Path(tmp) / (host + '.db')
        with path.open('wb') as f:
            subprocess.run(['ssh','-o','BatchMode=yes','-o','ConnectTimeout=15',host,remote],stdout=f,check=True)
        dbs[host] = sqlite3.connect('file:' + str(path) + '?mode=ro', uri=True)
    path=Path(tmp)/'baseline.db'
    with path.open('wb') as f:
        subprocess.run(['ssh','-o','BatchMode=yes','-o','ConnectTimeout=15','vmi','cat /opt/vmi-activation-20261201-r3/root/etc/x-ui/x-ui.db'],stdout=f,check=True)
    baseline=sqlite3.connect('file:'+str(path)+'?mode=ro',uri=True)
    a,b=dbs.values()
    result={}
    for table, key in [('clients',('id',)),('inbounds',('id',)),('client_inbounds',('client_id','inbound_id')),('client_traffics',('id',)),('client_global_traffics',('id',)),('client_external_links',('id',))]:
        cols=[r[1] for r in a.execute('pragma table_info('+table+')')]
        assert cols==[r[1] for r in b.execute('pragma table_info('+table+')')]
        ix=[cols.index(k) for k in key]
        def rows(c): return {tuple(row[i] for i in ix):row for row in c.execute('select * from '+table)}
        left,right=rows(a),rows(b)
        base=rows(baseline)
        shared=left.keys() & right.keys() & base.keys()
        differences={col:sum(left[k][i]!=right[k][i] for k in shared) for i,col in enumerate(cols)}
        result[table]={'tyvi_count':len(left),'tmi_count':len(right),'tyvi_only':len(left.keys()-right.keys()),'tmi_only':len(right.keys()-left.keys()),'different_columns':{k:v for k,v in differences.items() if v},'conflicting_columns':{col:sum(left[k][i]!=base[k][i] and right[k][i]!=base[k][i] and left[k][i]!=right[k][i] for k in shared) for i,col in enumerate(cols) if any(left[k][i]!=base[k][i] and right[k][i]!=base[k][i] and left[k][i]!=right[k][i] for k in shared)}}
    print(json.dumps(result,indent=2))
