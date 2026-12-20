package media

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"sort"
	"strings"
	"time"
)

const isoSectorSize = 2048

// ISOFile represents a file to place inside an ISO9660 filesystem (e.g. "openstack/latest/meta_data.json").
type ISOFile struct {
	Path    string
	Content []byte
}

type isoDirNode struct {
	name     string
	parent   *isoDirNode
	children map[string]*isoDirNode
	files    []*isoFileNode
	lba      uint32
	size     uint32
	dirIndex uint16
}

type isoFileNode struct {
	name    string
	content []byte
	lba     uint32
}

// BuildISO9660 generates a valid ECMA-119 ISO9660 image in pure Go with the
// given volumeID (e.g., "config-2" for OpenStack/Metal3 cloud-init configdrives).
func BuildISO9660(volumeID string, files []ISOFile) ([]byte, error) {
	if volumeID == "" {
		volumeID = "config-2"
	}

	root := &isoDirNode{
		name:     "",
		children: make(map[string]*isoDirNode),
	}
	root.parent = root

	for _, f := range files {
		clean := strings.Trim(strings.ReplaceAll(f.Path, "\\", "/"), "/")
		if clean == "" {
			continue
		}
		parts := strings.Split(clean, "/")
		cur := root
		for _, dirName := range parts[:len(parts)-1] {
			upper := strings.ToUpper(dirName)
			child, ok := cur.children[upper]
			if !ok {
				child = &isoDirNode{
					name:     dirName,
					parent:   cur,
					children: make(map[string]*isoDirNode),
				}
				cur.children[upper] = child
			}
			cur = child
		}
		cur.files = append(cur.files, &isoFileNode{
			name:    parts[len(parts)-1],
			content: f.Content,
		})
	}

	// Breadth-first traversal for ECMA-119 Path Table ordering.
	dirs := []*isoDirNode{root}
	for i := 0; i < len(dirs); i++ {
		d := dirs[i]
		d.dirIndex = uint16(i + 1)
		childKeys := make([]string, 0, len(d.children))
		for k := range d.children {
			childKeys = append(childKeys, k)
		}
		sort.Strings(childKeys)
		for _, k := range childKeys {
			dirs = append(dirs, d.children[k])
		}
		sort.Slice(d.files, func(a, b int) bool {
			return strings.ToUpper(d.files[a].name) < strings.ToUpper(d.files[b].name)
		})
	}

	// Layout:
	// Sectors 0..15: System Area (zeroed)
	// Sector 16: Primary Volume Descriptor
	// Sector 17: Volume Descriptor Set Terminator
	// Sector 18: L-Type Path Table (1 sector)
	// Sector 19: M-Type Path Table (1 sector)
	// Sectors 20+: Directories, then file extents
	const (
		pvdSector   = 16
		termSector  = 17
		lPathSector = 18
		mPathSector = 19
		firstData   = 20
	)

	nextLBA := uint32(firstData)
	// Assign directory LBAs (1 sector per directory; sufficient for configdrive layouts).
	for _, d := range dirs {
		d.lba = nextLBA
		d.size = isoSectorSize
		nextLBA++
	}
	// Assign file extent LBAs.
	for _, d := range dirs {
		for _, f := range d.files {
			f.lba = nextLBA
			sectors := (uint32(len(f.content)) + isoSectorSize - 1) / isoSectorSize
			if sectors == 0 {
				sectors = 1
			}
			nextLBA += sectors
		}
	}

	totalSectors := nextLBA
	img := make([]byte, int(totalSectors)*isoSectorSize)

	lPathBytes := encodePathTable(dirs, false)
	mPathBytes := encodePathTable(dirs, true)
	if len(lPathBytes) > isoSectorSize || len(mPathBytes) > isoSectorSize {
		return nil, fmt.Errorf("iso9660 path table exceeds single sector (%d bytes)", len(lPathBytes))
	}
	copy(img[lPathSector*isoSectorSize:], lPathBytes)
	copy(img[mPathSector*isoSectorSize:], mPathBytes)

	now := time.Now().UTC()
	// Write directory sectors.
	for _, d := range dirs {
		dirSector := img[int(d.lba)*isoSectorSize : int(d.lba+1)*isoSectorSize]
		offset := 0
		// "." entry
		dot := encodeDirRecord([]byte{0x00}, d.lba, d.size, 0x02, now)
		offset += copy(dirSector[offset:], dot)
		// ".." entry
		dotdot := encodeDirRecord([]byte{0x01}, d.parent.lba, d.parent.size, 0x02, now)
		offset += copy(dirSector[offset:], dotdot)

		// Child directories
		childKeys := make([]string, 0, len(d.children))
		for k := range d.children {
			childKeys = append(childKeys, k)
		}
		sort.Strings(childKeys)
		for _, k := range childKeys {
			child := d.children[k]
			rec := encodeDirRecord([]byte(child.name), child.lba, child.size, 0x02, now)
			if offset+len(rec) > isoSectorSize {
				return nil, fmt.Errorf("iso9660 directory %q exceeds single sector", d.name)
			}
			offset += copy(dirSector[offset:], rec)
		}

		// Files
		for _, f := range d.files {
			rec := encodeDirRecord([]byte(f.name+";1"), f.lba, uint32(len(f.content)), 0x00, now)
			if offset+len(rec) > isoSectorSize {
				return nil, fmt.Errorf("iso9660 directory %q exceeds single sector", d.name)
			}
			offset += copy(dirSector[offset:], rec)
		}
	}

	// Write file contents.
	for _, d := range dirs {
		for _, f := range d.files {
			copy(img[int(f.lba)*isoSectorSize:], f.content)
		}
	}

	// Write Primary Volume Descriptor (sector 16).
	pvd := img[pvdSector*isoSectorSize : (pvdSector+1)*isoSectorSize]
	pvd[0] = 0x01 // Primary Volume Descriptor
	copy(pvd[1:6], "CD001")
	pvd[6] = 0x01 // Version
	writePaddedASCII(pvd[8:40], "LINUX")
	writePaddedASCII(pvd[40:72], volumeID)
	putBothEndian32(pvd[80:88], totalSectors)
	putBothEndian16(pvd[120:124], 1) // Volume Set Size
	putBothEndian16(pvd[124:128], 1) // Volume Sequence Number
	putBothEndian16(pvd[128:132], isoSectorSize)
	putBothEndian32(pvd[132:140], uint32(len(lPathBytes)))
	binary.LittleEndian.PutUint32(pvd[140:144], lPathSector)
	binary.BigEndian.PutUint32(pvd[148:152], mPathSector)

	// Root directory record (34 bytes at offset 156..190).
	rootRec := encodeDirRecord([]byte{0x00}, root.lba, root.size, 0x02, now)
	copy(pvd[156:190], rootRec)

	writePaddedASCII(pvd[190:318], "")
	writePaddedASCII(pvd[318:446], "SARCASTIC")
	writePaddedASCII(pvd[446:574], "SARCASTIC")
	writePaddedASCII(pvd[574:702], "SARCASTIC")
	writeDecDateTime(pvd[813:830], now)
	writeDecDateTime(pvd[830:847], now)
	pvd[881] = 0x01 // File Structure Version

	// Write Volume Descriptor Set Terminator (sector 17).
	term := img[termSector*isoSectorSize : (termSector+1)*isoSectorSize]
	term[0] = 0xFF
	copy(term[1:6], "CD001")
	term[6] = 0x01

	return img, nil
}

func encodeDirRecord(id []byte, lba, size uint32, flags byte, ts time.Time) []byte {
	recLen := 33 + len(id)
	if recLen%2 != 0 {
		recLen++ // ECMA-119 padding byte when file identifier length is even
	}
	rec := make([]byte, recLen)
	rec[0] = byte(recLen)
	rec[1] = 0 // Extended attribute record length
	putBothEndian32(rec[2:10], lba)
	putBothEndian32(rec[10:18], size)
	rec[18] = byte(ts.Year() - 1900)
	rec[19] = byte(ts.Month())
	rec[20] = byte(ts.Day())
	rec[21] = byte(ts.Hour())
	rec[22] = byte(ts.Minute())
	rec[23] = byte(ts.Second())
	rec[24] = 0 // UTC offset
	rec[25] = flags
	putBothEndian16(rec[28:32], 1) // Volume sequence number
	rec[32] = byte(len(id))
	copy(rec[33:], id)
	return rec
}

func encodePathTable(dirs []*isoDirNode, bigEndian bool) []byte {
	var buf bytes.Buffer
	for _, d := range dirs {
		id := []byte(d.name)
		if len(id) == 0 {
			id = []byte{0x00}
		}
		buf.WriteByte(byte(len(id)))
		buf.WriteByte(0) // Extended attribute record length
		var lba [4]byte
		var parent [2]byte
		if bigEndian {
			binary.BigEndian.PutUint32(lba[:], d.lba)
			binary.BigEndian.PutUint16(parent[:], d.parent.dirIndex)
		} else {
			binary.LittleEndian.PutUint32(lba[:], d.lba)
			binary.LittleEndian.PutUint16(parent[:], d.parent.dirIndex)
		}
		buf.Write(lba[:])
		buf.Write(parent[:])
		buf.Write(id)
		if len(id)%2 != 0 {
			buf.WriteByte(0)
		}
	}
	return buf.Bytes()
}

func putBothEndian16(dst []byte, v uint16) {
	binary.LittleEndian.PutUint16(dst[0:2], v)
	binary.BigEndian.PutUint16(dst[2:4], v)
}

func putBothEndian32(dst []byte, v uint32) {
	binary.LittleEndian.PutUint32(dst[0:4], v)
	binary.BigEndian.PutUint32(dst[4:8], v)
}

func writePaddedASCII(dst []byte, s string) {
	for i := range dst {
		dst[i] = ' '
	}
	copy(dst, s)
}

func writeDecDateTime(dst []byte, t time.Time) {
	s := t.UTC().Format("2006010215040500")
	copy(dst[:16], s)
	dst[16] = 0
}
