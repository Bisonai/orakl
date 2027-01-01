package error

import (
	"fmt"
)

type Service int

const (
	Fetcher Service = iota
	Aggregator
	Reporter
	BootAPI
	Admin
	Dal
	Others
)

type ErrorCode int

const (
	NetworkError ErrorCode = iota
	DatabaseError
	InternalError
	InvalidInputError
	UnknownCaseError
	InvalidRaftMessageError
	InvalidBusMessageError
	MultipleError
)

var ServiceNames = map[Service]string{
	Fetcher:    "Fetcher",
	Aggregator: "Aggregator",
	Reporter:   "Reporter",
	BootAPI:    "BootAPI",
	Admin:      "Admin",
	Dal:        "Dal",
	Others:     "Others",
}

var ErrorCodes = map[ErrorCode]string{
	NetworkError:            "NetworkError",
	DatabaseError:           "DatabaseError",
	InternalError:           "InternalError",
	InvalidInputError:       "InvalidInputError",
	UnknownCaseError:        "UnknownCaseError",
	InvalidRaftMessageError: "InvalidRaftMessageError",
	InvalidBusMessageError:  "InvalidBusMessageError",
	MultipleError:           "MultipleError",
}

func (s Service) String() string {
	name, ok := ServiceNames[s]
	if !ok {
		return "UnknownService"
	}
	return name
}

func (e ErrorCode) String() string {
	code, ok := ErrorCodes[e]
	if !ok {
		return "UnknownErrorCode"
	}
	return code
}

type CustomError struct {
	Service Service
	Code    ErrorCode
	Message string
}

func (e *CustomError) Error() string {
	return fmt.Sprintf("Service: %s, Code: %s, Message: %s", e.Service, e.Code, e.Message)
}

var (
	ErrAdminRedisConnNotFound  = &CustomError{Service: Admin, Code: InternalError, Message: "redisconn not found"}
	ErrAdminMessageBusNotFound = &CustomError{Service: Admin, Code: InternalError, Message: "messagebus not found"}

	ErrAggregatorInvalidInitValue       = &CustomError{Service: Aggregator, Code: InvalidInputError, Message: "Invalid init value parameters"}
	ErrAggregatorUnhandledCustomMessage = &CustomError{Service: Aggregator, Code: UnknownCaseError, Message: "Unhandled custom message"}
	ErrAggregatorInvalidRaftMessage     = &CustomError{Service: Aggregator, Code: InvalidRaftMessageError, Message: "Invalid raft message"}
	ErrAggregatorNonLeaderRaftMessage   = &CustomError{Service: Aggregator, Code: InvalidRaftMessageError, Message: "Invalid raft message: message sent from non-leader"}
	ErrAggregatorNotFound               = &CustomError{Service: Aggregator, Code: InternalError, Message: "Aggregator not found"}
	ErrAggregatorCancelNotFound         = &CustomError{Service: Aggregator, Code: InternalError, Message: "Aggregator cancel function not found"}
	ErrAggregatorLifecycleInProgress    = &CustomError{Service: Aggregator, Code: InternalError, Message: "aggregator command already in progress"}
	ErrAggregatorShuttingDown           = &CustomError{Service: Aggregator, Code: InternalError, Message: "Aggregator app is shutting down"}
	ErrAggregatorEmptyProof             = &CustomError{Service: Aggregator, Code: InternalError, Message: "Empty proof"}

	ErrBusChannelNotFound  = &CustomError{Service: Others, Code: InternalError, Message: "Channel not found"}
	ErrBusMsgPublishFail   = &CustomError{Service: Others, Code: InternalError, Message: "Failed to send message to channel"}
	ErrBusParamNotFound    = &CustomError{Service: Others, Code: InternalError, Message: "Param not found in message"}
	ErrBusConvertParamFail = &CustomError{Service: Others, Code: InternalError, Message: "Failed to convert message param"}
	ErrBusParseParamFail   = &CustomError{Service: Others, Code: InternalError, Message: "Failed to parse message param"}
	ErrBusNonAdmin         = &CustomError{Service: Others, Code: InvalidBusMessageError, Message: "Non-admin bus message"}
	ErrBusUnknownCommand   = &CustomError{Service: Others, Code: InvalidBusMessageError, Message: "Unknown command"}

	ErrChainTransactionFail                  = &CustomError{Service: Others, Code: InternalError, Message: "transaction failed"}
	ErrChainTransactionUnconfirmed           = &CustomError{Service: Others, Code: InternalError, Message: "transaction sent but not confirmed in time"}
	ErrChainMineTimeout                      = &CustomError{Service: Others, Code: InternalError, Message: "timed out waiting for tx to be mined"}
	ErrChainEmptyNameParam                   = &CustomError{Service: Others, Code: InvalidInputError, Message: "empty name param"}
	ErrChainFailedToFindMethodSignatureMatch = &CustomError{Service: Others, Code: InternalError, Message: "failed to find method signature match"}
	ErrChainInvalidSignatureLength           = &CustomError{Service: Others, Code: InvalidInputError, Message: "invalid signature length"}
	ErrChainProviderUrlNotFound              = &CustomError{Service: Others, Code: InternalError, Message: "provider url not found"}
	ErrChainReporterUnsupportedChain         = &CustomError{Service: Others, Code: InvalidInputError, Message: "unsupported chain type"}
	ErrChainDelegatorUrlNotFound             = &CustomError{Service: Others, Code: InvalidInputError, Message: "delegator url not found"}
	ErrChainEmptySignedRawTx                 = &CustomError{Service: Others, Code: InvalidInputError, Message: "empty signed raw tx"}
	ErrChainPubKeyToECDSAFail                = &CustomError{Service: Others, Code: InternalError, Message: "failed to convert public key to ECDSA"}
	ErrChainSignerPKNotFound                 = &CustomError{Service: Others, Code: InvalidInputError, Message: "signer public key not found"}
	ErrChainSignerStoreNotSet                = &CustomError{Service: Others, Code: InternalError, Message: "signer state store not set"}
	ErrChainSignerNoWhitelistedKey           = &CustomError{Service: Others, Code: InternalError, Message: "no held signer key is currently whitelisted on-chain; refusing to sign"}
	ErrChainEmptyClientParam                 = &CustomError{Service: Others, Code: InvalidInputError, Message: "empty client param"}
	ErrChainEmptyAddressParam                = &CustomError{Service: Others, Code: InvalidInputError, Message: "empty address param"}
	ErrChainEmptyReporterParam               = &CustomError{Service: Others, Code: InvalidInputError, Message: "empty reporter param"}
	ErrChainEmptyFuncStringParam             = &CustomError{Service: Others, Code: InvalidInputError, Message: "empty function string param"}
	ErrChainEmptyChainIdParam                = &CustomError{Service: Others, Code: InvalidInputError, Message: "empty chain id param"}
	ErrChainEmptyToAddress                   = &CustomError{Service: Others, Code: InvalidInputError, Message: "to address is empty"}
	ErrChainWebsocketContractAddressNotfound = &CustomError{Service: Others, Code: InvalidInputError, Message: "websocket contract address not found"}
	ErrChainWebsocketChannelNotfound         = &CustomError{Service: Others, Code: InvalidInputError, Message: "websocket channel not found"}
	ErrChainEmptyEventNameStringParam        = &CustomError{Service: Others, Code: InvalidInputError, Message: "empty event name string param"}
	ErrChainWebsocketUrlNotProvided          = &CustomError{Service: Others, Code: InvalidInputError, Message: "websocket url not provided"}
	ErrChainSubmissionProxyContractNotFound  = &CustomError{Service: Others, Code: InvalidInputError, Message: "submission proxy contract not found"}
	ErrChainFailedToParseContractResult      = &CustomError{Service: Others, Code: InvalidInputError, Message: "failed to parse contract result"}
	ErrChainCachedAbiNotFound                = &CustomError{Service: Others, Code: InvalidInputError, Message: "cached abi not found"}

	ErrRdbHostNotFound           = &CustomError{Service: Others, Code: InternalError, Message: "REDIS_HOST not found"}
	ErrRdbPortNotFound           = &CustomError{Service: Others, Code: InternalError, Message: "REDIS_PORT not found"}
	ErrRediscriberRouterNotFound = &CustomError{Service: Others, Code: InternalError, Message: "Rediscriber router not found"}

	ErrFetcherCancelNotFound              = &CustomError{Service: Fetcher, Code: InternalError, Message: "Fetcher cancel function not found"}
	ErrFetcherInvalidType                 = &CustomError{Service: Fetcher, Code: InvalidInputError, Message: "Invalid fetcher type"}
	ErrFetcherNoDataFetched               = &CustomError{Service: Fetcher, Code: InternalError, Message: "No data fetched"}
	ErrFetcherInvalidDexFetcherDefinition = &CustomError{Service: Fetcher, Code: InvalidInputError, Message: "Invalid dex fetcher definition"}
	ErrFetcherInvalidInput                = &CustomError{Service: Fetcher, Code: InvalidInputError, Message: "Invalid input"}
	ErrFetcherDivisionByZero              = &CustomError{Service: Fetcher, Code: InternalError, Message: "Division by zero"}
	ErrLocalAggregatorCancelNotFound      = &CustomError{Service: Fetcher, Code: InternalError, Message: "LocalAggregator cancel function not found"}
	ErrLocalAggregatorZeroVolume          = &CustomError{Service: Fetcher, Code: InvalidInputError, Message: "Zero volume"}
	ErrFetcherUpdateSuperseded            = &CustomError{Service: Fetcher, Code: InternalError, Message: "fetcher update ended by another command, pairs without data for their new sources were not switched"}
	ErrFetcherLifecycleInProgress         = &CustomError{Service: Fetcher, Code: InternalError, Message: "fetcher start/stop/refresh already in progress"}
	ErrFetcherNoMatchingChainID           = &CustomError{Service: Fetcher, Code: InvalidInputError, Message: "No matching chain ID"}
	ErrFetcherFailedToGetDexResultSlice   = &CustomError{Service: Fetcher, Code: InternalError, Message: "Failed to get dex result slice"}
	ErrFetcherFailedBigIntConvert         = &CustomError{Service: Fetcher, Code: InternalError, Message: "Failed to convert to fetched data to big.Int"}
	ErrFetcherFeedNotFound                = &CustomError{Service: Fetcher, Code: InvalidInputError, Message: "Feed not found"}

	ErrLibP2pEmptyNonLocalAddress = &CustomError{Service: Others, Code: InternalError, Message: "Host has no non-local addresses"}
	ErrLibP2pFailToConnectPeer    = &CustomError{Service: Others, Code: InternalError, Message: "Failed to connect to peer"}

	ErrRaftLeaderIdMismatch = &CustomError{Service: Others, Code: InternalError, Message: "Leader id mismatch"}

	ErrReporterSubmissionProxyContractNotFound = &CustomError{Service: Reporter, Code: InternalError, Message: "SUBMISSION_PROXY_CONTRACT not found"}
	ErrReporterNotFound                        = &CustomError{Service: Reporter, Code: InternalError, Message: "Reporter not found"}
	ErrReporterEmptyConfigs                    = &CustomError{Service: Reporter, Code: InternalError, Message: "Empty configs"}
	ErrReporterResultCastToInterfaceFail       = &CustomError{Service: Reporter, Code: InternalError, Message: "Failed to cast result to interface"}
	ErrReporterResultCastToAddressFail         = &CustomError{Service: Reporter, Code: InternalError, Message: "Failed to cast result to address"}

	ErrDalEmptyProofParam      = &CustomError{Service: Dal, Code: InvalidInputError, Message: "Empty proof param"}
	ErrDalInvalidProofLength   = &CustomError{Service: Dal, Code: InvalidInputError, Message: "Invalid proof length"}
	ErrDalSignerNotWhitelisted = &CustomError{Service: Dal, Code: InternalError, Message: "Signer not whitelisted"}
	ErrDalEmptyValidProofs     = &CustomError{Service: Dal, Code: InternalError, Message: "Empty valid proofs"}
	ErrDalPortNotFound         = &CustomError{Service: Dal, Code: InternalError, Message: "Port not found"}
	ErrDalCollectorNotFound    = &CustomError{Service: Dal, Code: InternalError, Message: "Collector not found"}
	ErrDalHubNotFound          = &CustomError{Service: Dal, Code: InternalError, Message: "Hub not found"}
	ErrDalKeyCacheNotFound     = &CustomError{Service: Dal, Code: InternalError, Message: "Key cache not found"}
	ErrDalKeyStoreNotFound     = &CustomError{Service: Dal, Code: InternalError, Message: "Key store not found"}
	ErrDalFeedHashNotFound     = &CustomError{Service: Dal, Code: InternalError, Message: "Feed hash not found"}
	ErrDalEmptyConfigs         = &CustomError{Service: Dal, Code: InternalError, Message: "Empty config bundle"}
	ErrDalChainEnvNotFound     = &CustomError{Service: Dal, Code: InternalError, Message: "Chain env not found"}

	ErrReducerCastToFloatFail          = &CustomError{Service: Others, Code: InternalError, Message: "Failed to cast to float"}
	ErrReducerIndexCastToInterfaceFail = &CustomError{Service: Others, Code: InternalError, Message: "Failed to cast to interface from INDEX"}
	ErrReducerParseCastToInterfaceFail = &CustomError{Service: Others, Code: InternalError, Message: "Failed to cast to interface from PARSE"}
	ErrReducerParseCastToStringFail    = &CustomError{Service: Others, Code: InternalError, Message: "Failed to cast to string from PARSE"}
	ErrReducerParseCastToMapFail       = &CustomError{Service: Others, Code: InternalError, Message: "Failed to cast to map from PARSE"}
	ErrReducerMulCastToFloatFail       = &CustomError{Service: Others, Code: InternalError, Message: "Failed to cast to float from MUL"}
	ErrReducerDivCastToFloatFail       = &CustomError{Service: Others, Code: InternalError, Message: "Failed to cast to float from DIV"}
	ErrReducerDivDivsionByZero         = &CustomError{Service: Others, Code: InternalError, Message: "Division by zero from DIV"}
	ErrReducerDivFromCastToFloatFail   = &CustomError{Service: Others, Code: InternalError, Message: "Failed to cast to float from DIVFROM"}
	ErrReducerUnknownReducerFunc       = &CustomError{Service: Others, Code: InternalError, Message: "Unknown reducer function"}
	ErrRequestStatusNotOk              = &CustomError{Service: Others, Code: InternalError, Message: "Request status not OK"}
	ErrInvalidConfigBundle             = &CustomError{Service: Others, Code: InvalidInputError, Message: "Invalid config bundle"}
	ErrRequestInvalidMethod            = &CustomError{Service: Others, Code: InvalidInputError, Message: "Invalid method"}
	ErrCalculatorEmptyArr              = &CustomError{Service: Others, Code: InternalError, Message: "Empty array"}
	ErrReducerIndexOutOfBounds         = &CustomError{Service: Others, Code: InvalidInputError, Message: "Index out of bounds"}
	ErrReducerFindCastToListFail       = &CustomError{Service: Others, Code: InternalError, Message: "Failed to cast to list from FIND"}
	ErrReducerFindInvalidArgs          = &CustomError{Service: Others, Code: InvalidInputError, Message: "FIND args must be {\"key\": string, \"value\": string|number|bool}"}
	ErrReducerFindNoMatch              = &CustomError{Service: Others, Code: InternalError, Message: "No element matched FIND"}
	ErrReducerFindMultipleMatches      = &CustomError{Service: Others, Code: InternalError, Message: "Multiple elements matched FIND"}
	ErrReducerMeanCastToMapFail        = &CustomError{Service: Others, Code: InternalError, Message: "Failed to cast to map from MEAN"}
	ErrReducerMeanInvalidArgs          = &CustomError{Service: Others, Code: InvalidInputError, Message: "MEAN args must be a non-empty list of field names"}
	ErrReducerMeanFieldMissing         = &CustomError{Service: Others, Code: InternalError, Message: "Field missing for MEAN"}
)
