package backup

import (
	"debug/elf"
	"encoding/binary"
	"io"
)

// Web uploads and snapshots created on Windows carry no Unix execute bit.
// In this case accept only a native executable, never an implicit interpreter.
// Bound the header reads independently of untrusted offsets and counts. The
// target kernel still checks architecture and ABI before executing the copy.
func nativeProgram(src io.ReaderAt) bool {
	var ident [elf.EI_NIDENT]byte
	if _, err := src.ReadAt(ident[:], 0); err != nil || string(ident[:4]) != elf.ELFMAG || ident[elf.EI_VERSION] != byte(elf.EV_CURRENT) {
		return false
	}
	if abi := elf.OSABI(ident[elf.EI_OSABI]); abi != elf.ELFOSABI_NONE && abi != elf.ELFOSABI_LINUX {
		return false
	}
	var order binary.ByteOrder
	switch elf.Data(ident[elf.EI_DATA]) {
	case elf.ELFDATA2LSB:
		order = binary.LittleEndian
	case elf.ELFDATA2MSB:
		order = binary.BigEndian
	default:
		return false
	}
	var h elf.Header64
	r := io.NewSectionReader(src, 0, 1<<20)
	switch elf.Class(ident[elf.EI_CLASS]) {
	case elf.ELFCLASS64:
		if binary.Read(r, order, &h) != nil || int(h.Ehsize) != binary.Size(h) || int(h.Phentsize) != binary.Size(elf.Prog64{}) {
			return false
		}
	case elf.ELFCLASS32:
		var s elf.Header32
		if binary.Read(r, order, &s) != nil || int(s.Ehsize) != binary.Size(s) || int(s.Phentsize) != binary.Size(elf.Prog32{}) {
			return false
		}
		h = elf.Header64{Type: s.Type, Machine: s.Machine, Version: s.Version, Entry: uint64(s.Entry), Phoff: uint64(s.Phoff), Ehsize: s.Ehsize, Phnum: s.Phnum, Phentsize: s.Phentsize}
	default:
		return false
	}
	if elf.Type(h.Type) != elf.ET_EXEC && elf.Type(h.Type) != elf.ET_DYN || h.Entry == 0 || h.Machine == 0 || h.Version != uint32(elf.EV_CURRENT) ||
		h.Phoff < uint64(h.Ehsize) || h.Phoff > 1<<20 || h.Phnum > 1024 {
		return false
	}
	if _, err := r.Seek(int64(h.Phoff), io.SeekStart); err != nil {
		return false
	}
	for range h.Phnum {
		var p elf.Prog64
		if elf.Class(ident[elf.EI_CLASS]) == elf.ELFCLASS64 {
			if binary.Read(r, order, &p) != nil {
				return false
			}
		} else {
			var s elf.Prog32
			if binary.Read(r, order, &s) != nil {
				return false
			}
			p = elf.Prog64{Type: s.Type, Flags: s.Flags, Off: uint64(s.Off), Vaddr: uint64(s.Vaddr), Filesz: uint64(s.Filesz), Memsz: uint64(s.Memsz)}
		}
		if elf.ProgType(p.Type) == elf.PT_LOAD && elf.ProgFlag(p.Flags)&elf.PF_X != 0 && p.Filesz <= p.Memsz && h.Entry >= p.Vaddr && h.Entry-p.Vaddr < p.Filesz {
			if p.Off > 1<<63-1 || p.Filesz > 1<<63-1-p.Off {
				return false
			}
			_, err := src.ReadAt(ident[:1], int64(p.Off+p.Filesz-1))
			return err == nil
		}
	}
	return false
}
