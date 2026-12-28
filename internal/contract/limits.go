package contract

const (
	MaxWaitMS = 30000

	// CertWarnDays is how long before a certificate expires everyone is told.
	CertWarnDays = 30

	MaxRequestIDBytes = 128
	MaxNameBytes      = 64
	MaxPaneIDBytes    = 128
	MaxReasonBytes    = 256
	MaxTestNameBytes  = 256

	// MaxJSONBytes bounds any JSON request body, including a runner result.
	MaxJSONBytes = 128 << 10
	// MaxFailureBytes bounds the first failure's message.
	MaxFailureBytes = 16 << 10
	MaxLogBytes     = 16 << 20
	MaxJUnitBytes   = 8 << 20

	MaxSnapshotBytes         = 64 << 20  // compressed, as uploaded
	MaxSnapshotUnpackedBytes = 512 << 20 // sum of file sizes
	MaxSnapshotFiles         = 50000
	MaxSnapshotPathBytes     = 1024

	// MaxPageBytes is the most raw text the hub puts in one result page.
	MaxPageBytes = 2048
)

// Reply budgets, in bytes of the serialized MCP tool result.
const (
	MaxAckReply     = 256
	MaxStatusReply  = 512 // also passes and errors
	MaxFailureReply = 2048
)
