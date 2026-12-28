package sqlserver

import (
	"encoding/binary"
	"encoding/hex"
	"errors"
	"strings"

	"dcraft/platform/internal/contract"
)

// lsn is a log sequence number. SQL Server gives every transaction the number of its commit.
type lsn [10]byte

func lsnOf(raw []byte) (lsn, bool) {
	var l lsn
	if len(raw) != len(l) {
		return l, false
	}
	copy(l[:], raw)
	return l, l != lsn{}
}

func (l lsn) MarshalText() ([]byte, error) { return []byte("0x" + hex.EncodeToString(l[:])), nil }

func (l *lsn) UnmarshalText(text []byte) error {
	raw, err := hex.DecodeString(strings.TrimPrefix(string(text), "0x"))
	if err != nil || len(raw) != len(l) {
		return errors.New("a saved log sequence number is not valid")
	}
	copy(l[:], raw)
	return nil
}

func (l lsn) compare(m lsn) int { return strings.Compare(string(l[:]), string(m[:])) }

// next is the smallest number after l, as sys.fn_cdc_increment_lsn.
func (l lsn) next() lsn {
	for i := len(l) - 1; i >= 0; i-- {
		if l[i]++; l[i] != 0 {
			break
		}
	}
	return l
}

// before is the largest number before l, as sys.fn_cdc_decrement_lsn.
func (l lsn) before() lsn {
	for i := len(l) - 1; i >= 0; i-- {
		if l[i]--; l[i] != 0xff {
			break
		}
	}
	return l
}

// done is larger than the number of any change inside one transaction.
const done = 1 << 40

// pos is the position of change number item of the transaction that committed at l. The changes
// of a table are numbered in the order of __$command_id, so a second read gives the same numbers.
func (l lsn) pos(item uint64) contract.Pos {
	return contract.Pos{binary.BigEndian.Uint64(l[:8]), uint64(binary.BigEndian.Uint16(l[8:])), item}
}

// safe is the position after all changes of the transaction at l. Rows of a table that is read
// again get positions right after it, and so before every later change.
func (l lsn) safe() contract.Pos { return l.pos(done) }
