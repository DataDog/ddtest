#!/usr/bin/env python
import json
import sys
from importlib import metadata

# The installed distributions as sorted name==version lines, and the framework distribution
# sys.argv[3] with the ones that register its plugin entry point group sys.argv[2].
group, framework = sys.argv[2], sys.argv[3].lower()
distributions = set()
plugins = {}
for distribution in metadata.distributions():
    name = distribution.metadata["Name"]
    if not name:
        continue
    name = name.lower()
    distributions.add(name + "==" + distribution.version)
    if name == framework or any(entry.group == group for entry in distribution.entry_points):
        plugins[name] = distribution.version

with open(sys.argv[1], "w") as f:
    json.dump({"distributions": sorted(distributions), "plugins": plugins}, f)
