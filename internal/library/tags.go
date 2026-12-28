package library

import (
	"os"
	"strings"
)

// 本文件是"轻量级标签解析"：只提取 TITLE/ARTIST，够 v1 用即可。
// 不追求完整 ID3/Vorbis 支持——解析失败一律退回文件名。

// readHead 读取文件头部 n 字节（标签通常在最前面）。
func readHead(path string, n int64) []byte {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	buf := make([]byte, n)
	m, err := f.Read(buf)
	if m <= 0 {
		return nil
	}
	return buf[:m]
}

// id3v2Title 解析 ID3v2.2/2.3/2.4 头部，返回 TIT2(或 TT2)/TPE1(或 TP1)。
func id3v2Title(path string) (title, artist string) {
	data := readHead(path, 64*1024)
	if len(data) < 10 || string(data[:3]) != "ID3" {
		return "", ""
	}
	major := data[3]
	if major < 2 || major > 4 {
		return "", ""
	}
	tagSize := int(data[6])<<21 | int(data[7])<<14 | int(data[8])<<7 | int(data[9])
	end := min(10+tagSize, len(data))

	// ID3v2.2 的帧 ID 只有 3 字节，帧大小 3 字节。
	idLen, sizeLen := 4, 4
	titID, artID := "TIT2", "TPE1"
	if major == 2 {
		idLen, sizeLen = 3, 3
		titID, artID = "TT2", "TP1"
	}
	pos := 10
	for pos+idLen+sizeLen <= end {
		id := string(data[pos : pos+idLen])
		if id == "\x00\x00\x00\x00" || id == "\x00\x00\x00" {
			break // padding
		}
		var size int
		if major == 4 {
			// v2.4 帧大小同样是 synchsafe 编码
			b := data[pos+idLen : pos+idLen+4]
			size = int(b[0])<<21 | int(b[1])<<14 | int(b[2])<<7 | int(b[3])
		} else {
			for i := 0; i < sizeLen; i++ {
				size = size<<8 | int(data[pos+idLen+i])
			}
		}
		bodyStart := pos + idLen + sizeLen
		if size <= 0 || bodyStart+size > end {
			break
		}
		body := data[bodyStart : bodyStart+size]
		switch id {
		case titID:
			if s := decodeID3Text(body); s != "" {
				title = s
			}
		case artID:
			if s := decodeID3Text(body); s != "" {
				artist = s
			}
		}
		if title != "" && artist != "" {
			return title, artist
		}
		pos = bodyStart + size
	}
	return title, artist
}

// decodeID3Text 处理帧体的编码字节：0=latin1, 1=UTF-16(BOM), 2=UTF-16BE, 3=UTF-8。
func decodeID3Text(body []byte) string {
	if len(body) == 0 {
		return ""
	}
	enc, text := body[0], body[1:]
	var s string
	switch enc {
	case 0, 3:
		s = strings.TrimRight(string(text), "\x00")
	case 1:
		if len(text) >= 2 {
			s = decodeUTF16(text)
		}
	case 2:
		s = utf16BE(text)
	}
	return strings.TrimSpace(s)
}

// decodeUTF16 按文件头 BOM 解码 UTF-16 文本。
func decodeUTF16(b []byte) string {
	if len(b) < 2 {
		return ""
	}
	var be bool
	switch {
	case b[0] == 0xFE && b[1] == 0xFF:
		be, b = true, b[2:]
	case b[0] == 0xFF && b[1] == 0xFE:
		be, b = false, b[2:]
	default:
		be = true // 无 BOM 时猜大端
	}
	return decodeUTF16Units(b, be)
}

func utf16BE(b []byte) string { return decodeUTF16Units(b, true) }

// decodeUTF16Units 把原始 UTF-16 字节流按端序解码成字符串。
func decodeUTF16Units(b []byte, be bool) string {
	units := make([]uint16, 0, len(b)/2)
	for i := 0; i+1 < len(b); i += 2 {
		var u uint16
		if be {
			u = uint16(b[i])<<8 | uint16(b[i+1])
		} else {
			u = uint16(b[i+1])<<8 | uint16(b[i])
		}
		units = append(units, u)
	}
	return strings.TrimRight(string(runeDecode(units)), "\x00")
}

// runeDecode 把 UTF-16 码元（含代理对）转成 Go 字符串。
func runeDecode(units []uint16) []rune {
	out := make([]rune, 0, len(units))
	for i := 0; i < len(units); i++ {
		u := units[i]
		if u >= 0xD800 && u <= 0xDBFF && i+1 < len(units) {
			lo := units[i+1]
			if lo >= 0xDC00 && lo <= 0xDFFF {
				out = append(out, ((rune(u)-0xD800)<<10|(rune(lo)-0xDC00))+0x10000)
				i++
				continue
			}
		}
		if u == 0 {
			break
		}
		out = append(out, rune(u))
	}
	return out
}

// flacTitle 解析 FLAC 元数据块（type 4 = VORBIS_COMMENT）。
func flacTitle(path string) (title, artist string) {
	data := readHead(path, 128*1024)
	if len(data) < 4 || string(data[:4]) != "fLaC" {
		return "", ""
	}
	pos := 4
	for pos+4 <= len(data) {
		header := data[pos]
		last := header&0x80 != 0
		blockType := header & 0x7F
		size := int(data[pos+1])<<16 | int(data[pos+2])<<8 | int(data[pos+3])
		bodyStart := pos + 4
		if bodyStart+size > len(data) {
			break
		}
		if blockType == 4 { // VORBIS_COMMENT
			t, a := parseVorbisComment(data[bodyStart : bodyStart+size])
			if t != "" {
				title = t
			}
			if a != "" {
				artist = a
			}
			if title != "" && artist != "" {
				return title, artist
			}
		}
		if last {
			break
		}
		pos = bodyStart + size
	}
	return title, artist
}

// parseVorbisComment 解析 Vorbis Comment 结构，取 TITLE=/ARTIST= 项。
func parseVorbisComment(b []byte) (title, artist string) {
	if len(b) < 4 {
		return "", ""
	}
	vendorLen := int(le32(b[0:4]))
	pos := 4 + vendorLen
	if pos+4 > len(b) {
		return "", ""
	}
	count := int(le32(b[pos : pos+4]))
	pos += 4
	for i := 0; i < count && pos+4 <= len(b); i++ {
		l := int(le32(b[pos : pos+4]))
		pos += 4
		if l <= 0 || pos+l > len(b) {
			break
		}
		kv := string(b[pos : pos+l])
		pos += l
		if j := strings.IndexByte(kv, '='); j > 0 {
			key := strings.ToUpper(kv[:j])
			val := kv[j+1:]
			switch key {
			case "TITLE":
				if title == "" {
					title = val
				}
			case "ARTIST":
				if artist == "" {
					artist = val
				}
			}
		}
	}
	return title, artist
}

func le32(b []byte) uint32 {
	return uint32(b[0]) | uint32(b[1])<<8 | uint32(b[2])<<16 | uint32(b[3])<<24
}
