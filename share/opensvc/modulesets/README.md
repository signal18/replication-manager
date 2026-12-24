# The configurator's modulesets, as source files

Each directory is one moduleset: `make modulesets` builds `share/opensvc/moduleset_<name>.json`
from it, byte for byte (`tools/moduleset`, `utils/moduleset`); `make modulesets-check` fails when an
export is not the build of its tree. Edit the tree, never the export.

    <moduleset>/moduleset.json                 the modulesets, the filtersets, the order of the
                                               rulesets, the style the export is written in
    <moduleset>/rulesets/<ruleset>/ruleset.json   the ruleset: type, public, filterset (fset_name,
                                               whose last segment is the tag repman matches),
                                               child rulesets, its variables (class, name; for a
                                               file, its path, mode and owner)
    <moduleset>/rulesets/<ruleset>/<variable>[.<ext>]   the content of a file variable, as it is

A file variable's `var_value` in `ruleset.json` is `{"$style": ..., "$value": {...}}`: the
object written into the export, its `fmt` naming the content file (`@file:<name>`). A variable
whose value cannot be split exactly (a directory, a value with a carriage return) keeps its
`var_value` string as it is.

`go run ./tools/moduleset decompile -in share/opensvc/moduleset_<name>.json` writes the tree of an
export (to take a change made on the collector into the tree, then compare).

## Feeding the collector

`go run ./tools/moduleset feed -name <moduleset> -groups-like <moduleset>` writes the build of a tree
into an OpenSVC collector: what is missing is created and attached (rulesets, variables, filtersets
and their tag filter, child rulesets, modulesets), a variable whose value differs and a ruleset's
type and public flag are set back to the tree's; nothing is ever deleted or detached. Every object
gets the publication and responsible groups of the moduleset `-groups-like` (or
`COLLECTOR_GROUPS_LIKE`) names. The connection comes from the environment only:

    COLLECTOR_API        the collector's REST API root (…/init/rest/api); no default
    COLLECTOR_USER       the collector account
    COLLECTOR_PASSWORD   its password (never printed)
    COLLECTOR_DRY_RUN=1  read only, log the writes it would do (BO_DRY_RUN=1 is accepted too)
