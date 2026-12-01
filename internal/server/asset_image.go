package server

import "encoding/binary"

func imageDimensions(b []byte) (uint32, uint32) {
	le, be := binary.LittleEndian, binary.BigEndian
	switch {
	case len(b) >= 24 && string(b[:4]) == "\x89PNG" && string(b[12:16]) == "IHDR":
		return be.Uint32(b[16:]), be.Uint32(b[20:])
	case len(b) >= 10 && string(b[:4]) == "GIF8":
		return uint32(le.Uint16(b[6:])), uint32(le.Uint16(b[8:]))
	case len(b) >= 16 && string(b[:4]) == "RIFF" && string(b[8:12]) == "WEBP":
		switch string(b[12:16]) {
		case "VP8 ":
			if len(b) >= 30 {
				return uint32(le.Uint16(b[26:]) & 0x3fff), uint32(le.Uint16(b[28:]) & 0x3fff)
			}
		case "VP8L":
			if len(b) >= 25 {
				packed := le.Uint32(b[21:])
				return (packed & 0x3fff) + 1, ((packed >> 14) & 0x3fff) + 1
			}
		case "VP8X":
			if len(b) >= 30 {
				return 1 + (le.Uint32(b[24:]) & 0xffffff), 1 + (le.Uint32(b[26:]) >> 8)
			}
		}
	case len(b) >= 4 && b[0] == 0xff && b[1] == 0xd8:
		return jpegDimensions(b)
	}
	return 0, 0
}

func jpegDimensions(b []byte) (uint32, uint32) {
	rotated := false
	for i := 2; i+9 <= len(b) && b[i] == 0xff; {
		m := b[i+1]
		switch {
		case m == 0xff:
			i++
			continue
		case m == 0xd9 || m == 0xda:
			return 0, 0
		case m == 1 || m >= 0xd0 && m <= 0xd7:
			i += 2
			continue
		case m >= 0xc0 && m <= 0xcf && m != 0xc4 && m != 0xc8 && m != 0xcc:
			h, w := uint32(binary.BigEndian.Uint16(b[i+5:])), uint32(binary.BigEndian.Uint16(b[i+7:]))
			if rotated {
				return h, w
			}
			return w, h
		}
		end := i + 2 + int(binary.BigEndian.Uint16(b[i+2:]))
		if m == 0xe1 && !rotated && end >= i+4 {
			rotated = exifRotated(b[i+4 : min(end, len(b))])
		}
		i = end
	}
	return 0, 0
}

func exifRotated(b []byte) bool {
	if len(b) < 14 || string(b[:4]) != "Exif" {
		return false
	}
	tiff := b[6:]
	var order binary.ByteOrder
	switch string(tiff[:2]) {
	case "II":
		order = binary.LittleEndian
	case "MM":
		order = binary.BigEndian
	default:
		return false
	}
	start := int64(order.Uint32(tiff[4:8]))
	if start+2 > int64(len(tiff)) {
		return false
	}
	entries := order.Uint16(tiff[start:])
	for offset := start + 2; entries > 0 && offset+12 <= int64(len(tiff)); offset += 12 {
		if order.Uint16(tiff[offset:]) == 0x112 {
			value := order.Uint16(tiff[offset+8:])
			return value >= 5 && value <= 8
		}
		entries--
	}
	return false
}
