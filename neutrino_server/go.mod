module github.com/m0wer/neutrino-api/neutrino_server

go 1.27.5

require (
	github.com/btcsuite/btcd v0.28.0
	github.com/btcsuite/btcd/address/v2 v2.0.1
	github.com/btcsuite/btcd/btcutil/v2 v2.0.3
	github.com/btcsuite/btcd/chaincfg/v2 v2.0.1
	github.com/btcsuite/btcd/chainhash/v2 v2.0.0
	github.com/btcsuite/btcd/txscript/v2 v2.0.2
	github.com/btcsuite/btcd/wire/v2 v2.0.2
	github.com/btcsuite/btclog v1.0.0
	github.com/btcsuite/btcwallet/walletdb v1.6.0
	github.com/gorilla/mux v1.8.1
	github.com/lightninglabs/neutrino v0.18.0
	go.etcd.io/bbolt v1.5.1
	golang.org/x/net v0.65.0
)

replace github.com/lightninglabs/neutrino => github.com/m0wer/neutrino v0.0.0-20260823192754-eae1fa650415

require (
	github.com/aead/siphash v1.0.1 // indirect
	github.com/btcsuite/btcd/btcec/v2 v2.5.1 // indirect
	github.com/btcsuite/btcd/v2transport v1.1.1 // indirect
	github.com/btcsuite/btcwallet/wallet/txauthor v1.5.0 // indirect
	github.com/btcsuite/btcwallet/wtxmgr v1.7.0 // indirect
	github.com/davecgh/go-spew v1.1.2-0.20180830191138-d8f796af33cc // indirect
	github.com/decred/dcrd/container/lru v1.0.0 // indirect
	github.com/decred/dcrd/crypto/blake256 v1.1.0 // indirect
	github.com/decred/dcrd/dcrec/secp256k1/v4 v4.4.1 // indirect
	github.com/gorilla/websocket v1.5.3 // indirect
	github.com/kkdai/bstream v1.0.0 // indirect
	github.com/lightninglabs/neutrino/cache v1.1.4 // indirect
	github.com/lightningnetwork/lnd/clock v1.2.0 // indirect
	github.com/lightningnetwork/lnd/fn/v2 v2.0.10 // indirect
	github.com/lightningnetwork/lnd/queue v1.3.0 // indirect
	github.com/lightningnetwork/lnd/ticker v1.2.0 // indirect
	github.com/stretchr/objx v0.9.0 // indirect
	github.com/stretchr/testify v1.12.1 // indirect
	go.yaml.in/yaml/v3 v3.0.6 // indirect
	golang.org/x/crypto v0.62.0 // indirect
	golang.org/x/exp v0.0.0-20261218190411-d2ce13eaf1d9 // indirect
	golang.org/x/sync v0.25.0 // indirect
	golang.org/x/sys v0.51.0 // indirect
	golang.org/x/time v0.16.0 // indirect
)
