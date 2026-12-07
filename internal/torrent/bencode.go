package torrent

import (
	"bytes"
	"errors"
	"strconv"
	"strings"
)

func parseSelectSet(spec string) map[int]bool {
	spec = strings.TrimSpace(spec)
	if spec == "" {
		return nil
	}
	out := make(map[int]bool)
	for _, part := range strings.Split(spec, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if loStr, hiStr, ok := strings.Cut(part, "-"); ok {
			lo, err1 := strconv.Atoi(strings.TrimSpace(loStr))
			hi, err2 := strconv.Atoi(strings.TrimSpace(hiStr))
			if err1 != nil || err2 != nil || lo < 1 || hi < lo {
				continue
			}
			if hi-lo > 100000 {
				hi = lo + 100000
			}
			for i := lo; i <= hi; i++ {
				out[i] = true
			}
			continue
		}
		if idx, err := strconv.Atoi(part); err == nil && idx >= 1 {
			out[idx] = true
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func TorrentTotalSize(data []byte, selectFile string) int64 {
	if len(data) == 0 || data[0] != 'd' {
		return 0
	}
	pos := 1
	for pos < len(data) && data[pos] != 'e' {
		k, next, err := readBencodeBytes(data, pos)
		if err != nil {
			return 0
		}
		pos = next
		if string(k) == "info" {
			return parseInfoSize(data, pos, parseSelectSet(selectFile))
		}
		end, err := skipBencode(data, pos)
		if err != nil {
			return 0
		}
		pos = end
	}
	return 0
}

func parseInfoSize(data []byte, pos int, selected map[int]bool) int64 {
	if pos >= len(data) || data[pos] != 'd' {
		return 0
	}
	pos++
	var singleLen int64
	var filesTotal int64
	hasFiles := false

	for pos < len(data) && data[pos] != 'e' {
		k, next, err := readBencodeBytes(data, pos)
		if err != nil {
			return 0
		}
		pos = next
		switch string(k) {
		case "length":
			val, end, err := readBencodeInt(data, pos)
			if err != nil {
				return 0
			}
			singleLen = val
			pos = end
		case "files":
			tot, end, err := parseFilesList(data, pos, selected)
			if err != nil {
				return 0
			}
			filesTotal = tot
			hasFiles = true
			pos = end
		default:
			end, err := skipBencode(data, pos)
			if err != nil {
				return 0
			}
			pos = end
		}
	}
	if hasFiles {
		return filesTotal
	}
	return singleLen
}

func parseFilesList(data []byte, pos int, selected map[int]bool) (int64, int, error) {
	if pos >= len(data) || data[pos] != 'l' {
		return 0, 0, errors.New("expected list")
	}
	pos++
	var total int64
	idx := 0
	for pos < len(data) && data[pos] != 'e' {
		if data[pos] != 'd' {
			return 0, 0, errors.New("expected dict in files list")
		}
		idx++
		pos++
		var fileLen int64
		for pos < len(data) && data[pos] != 'e' {
			k, next, err := readBencodeBytes(data, pos)
			if err != nil {
				return 0, 0, err
			}
			pos = next
			if string(k) == "length" {
				v, end, err := readBencodeInt(data, pos)
				if err != nil {
					return 0, 0, err
				}
				fileLen = v
				pos = end
			} else {
				end, err := skipBencode(data, pos)
				if err != nil {
					return 0, 0, err
				}
				pos = end
			}
		}
		if pos >= len(data) || data[pos] != 'e' {
			return 0, 0, errors.New("unterminated dict")
		}
		pos++
		if selected == nil || selected[idx] {
			total += fileLen
		}
	}
	if pos >= len(data) || data[pos] != 'e' {
		return 0, 0, errors.New("unterminated list")
	}
	return total, pos + 1, nil
}

func readBencodeBytes(data []byte, pos int) ([]byte, int, error) {
	if pos >= len(data) {
		return nil, 0, errors.New("eof")
	}
	colon := bytes.IndexByte(data[pos:], ':')
	if colon <= 0 {
		return nil, 0, errors.New("invalid byte string length")
	}
	n, err := strconv.Atoi(string(data[pos : pos+colon]))
	if err != nil || n < 0 {
		return nil, 0, errors.New("bad byte string length")
	}
	start := pos + colon + 1
	end := start + n
	if end > len(data) {
		return nil, 0, errors.New("truncated byte string")
	}
	return data[start:end], end, nil
}

func readBencodeInt(data []byte, pos int) (int64, int, error) {
	if pos >= len(data) || data[pos] != 'i' {
		return 0, 0, errors.New("expected int")
	}
	end := bytes.IndexByte(data[pos+1:], 'e')
	if end < 0 {
		return 0, 0, errors.New("unterminated int")
	}
	v, err := strconv.ParseInt(string(data[pos+1:pos+1+end]), 10, 64)
	if err != nil {
		return 0, 0, err
	}
	return v, pos + 1 + end + 1, nil
}

func skipBencode(data []byte, pos int) (int, error) {
	if pos >= len(data) {
		return 0, errors.New("eof")
	}
	switch data[pos] {
	case 'i':
		_, next, err := readBencodeInt(data, pos)
		return next, err
	case 'l', 'd':
		pos++
		for pos < len(data) && data[pos] != 'e' {
			next, err := skipBencode(data, pos)
			if err != nil {
				return 0, err
			}
			pos = next
		}
		if pos >= len(data) || data[pos] != 'e' {
			return 0, errors.New("unterminated container")
		}
		return pos + 1, nil
	default:
		_, next, err := readBencodeBytes(data, pos)
		return next, err
	}
}
