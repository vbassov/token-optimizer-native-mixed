package dbcore

// DbCacheRaise is an exception Python raises (and a caller up the stack catches).
type DbCacheRaise struct{ Why string }
