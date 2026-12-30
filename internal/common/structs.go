package common

type InternalKey struct {
	Key       []byte
	Lsn       LsnType
	EntryType EntryType
}

type ContinuationToken struct {
	Key []byte
}

type RangeData struct {
	Key   []byte
	Value []byte
}

type RangeResponse struct {
	Data              []RangeData
	ContinuationToken *ContinuationToken
	Err               error
}
