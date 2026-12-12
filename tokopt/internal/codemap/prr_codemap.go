package codemap

import "github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"

// PrrCodemapSchema is codemap_ledger._SCHEMA, byte for byte (sqlite_master
// keeps its text). It lives in store, which the Read hook's spooled writes use.
const PrrCodemapSchema = store.TrendsCodemapSchemaSQL
