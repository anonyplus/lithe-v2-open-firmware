"""Fail-closed patch of the pinned, open upstream sources; no vendor code."""
from pathlib import Path
import subprocess,json,hashlib,re
root=Path('/src/shairport-sync')
assert subprocess.check_output(['git','-C',str(root),'rev-parse','HEAD'],text=True).strip()=='0a34fbda83724cc06266aadcf7c88acc8fef4e7d'
record={}
for name in ('audio.c','Makefile.am','player.c','shairport.c'):
    path=root/name;source=path.read_text();record[name]={'before_sha256':hashlib.sha256(source.encode()).hexdigest()}
    if name=='audio.c':
        needle='static audio_output *outputs[] = {';assert source.count(needle)==1
        source=source.replace(needle,'extern audio_output audio_native;\n'+needle+'\n    &audio_native,')
    elif name=='Makefile.am':
        needle='shairport_sync_SOURCES = shairport.c';assert source.count(needle)==1
        source=source.replace(needle,'shairport_sync_SOURCES = audio_native.c shairport.c')
    elif name=='player.c':
        # Pass the actual upstream connection number at every output callback.
        # Old player cleanup cannot act on a later connection's backend epoch.
        needle='#include "common.h"';assert source.count(needle)==1
        source=source.replace(needle,needle+'\nextern void speaker_native_connection(unsigned int connection);')
        source,count=re.subn(r'config\.output->(get_configuration|configure|play|stop|flush|prepare)\(',lambda m:'(speaker_native_connection((unsigned int)conn->connection_number), config.output->'+m[1]+')(',source)
        assert count==15,count
        record[name]['bound_callback_calls']=count
    else:
        needle='  config.output->init(argc - audio_arg, argv + audio_arg);';assert source.count(needle)==1
        source=source.replace(needle,'  int speaker_native_init_status = config.output->init(argc - audio_arg, argv + audio_arg);\n  if (strcmp(config.output->name, "native") == 0 && speaker_native_init_status != 0)\n    die("native backend initialization failed (%d)", speaker_native_init_status);')
    path.write_text(source);record[name]['after_sha256']=hashlib.sha256(source.encode()).hexdigest()
Path('/opt/lab/native-patch.json').write_text(json.dumps(record,indent=2))
