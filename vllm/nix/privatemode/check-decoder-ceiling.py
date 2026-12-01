"""Fail unless the guest build and the wheel's declared ceiling name the same
demuxers and decoders.

The decoder's startup check proves only ceiling ⊆ build. Usage:
check-decoder-ceiling.py PATH/_policy.py COMPONENTS_JSON
"""

import importlib.util
import json
import sys

spec = importlib.util.spec_from_file_location("policy", sys.argv[1])
policy = sys.modules["policy"] = importlib.util.module_from_spec(spec)
spec.loader.exec_module(policy)
components = json.loads(sys.argv[2])
# FFmpeg's configure name for the MPEG-PS demuxer differs from its runtime name.
demuxers = {"mpeg" if name == "mpegps" else name for name in components["demuxer"]}
if demuxers != set(policy.AUDITED_AUDIO_FORMATS):
    sys.exit(f"Guest demuxers {sorted(demuxers)} differ from AUDITED_AUDIO_FORMATS")
if set(components["decoder"]) != set(policy.AUDITED_AUDIO_CODECS):
    sys.exit(
        f"Guest decoders {sorted(components['decoder'])} differ from "
        "AUDITED_AUDIO_CODECS"
    )
