// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package gbl

import (
	"debug/dwarf"
	"debug/elf"
	"debug/macho"
	"debug/pe"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
	"slices"
	"strconv"
	"strings"
)

// dwarfParamNames retains usable input names and scoped first-type identity for one source position.
type dwarfParamNames struct {
	// names holds input parameter slots in declaration order.
	names []string
	// firstType retains the compiler's scoped type identity; reflection drops local ·N suffixes.
	firstType string
	// ambiguous marks duplicate source positions with conflicting parameter names.
	ambiguous bool
}

// buildDWARFIndexFor reads handler metadata from executable DWARF, never source files; nil targets request all positions.
func buildDWARFIndexFor(targets map[string]struct{}) (map[string]dwarfParamNames, error) {
	var exe string
	if runtime.GOOS == "linux" || runtime.GOOS == "android" {
		// Opening procfs keeps the running image's identity after its pathname is replaced or unlinked.
		exe = "/proc/self/exe"
	} else {
		var err error
		exe, err = os.Executable()
		if err != nil {
			return nil, err
		}
	}
	data, err := openSelfDWARF(exe)
	if data == nil {
		return nil, err
	}
	return buildDWARFIndexFromData(data, targets)
}

// dwarfSubprogramInfo retains declaration context and input metadata until forward origins can be resolved.
type dwarfSubprogramInfo struct {
	// entry identifies the subprogram and its declaration attributes.
	entry *dwarf.Entry
	// files is the compilation-unit file table used by declaration attributes.
	files []*dwarf.LineFile
	// names stores direct input parameter slots in declaration order.
	names []string
	// firstType points to the first input type, including unnamed input slots.
	firstType dwarf.Offset
}

// dwarfSubprogramOrigin returns the abstract-origin offset from supported DWARF
// attribute representations.
func dwarfSubprogramOrigin(entry *dwarf.Entry) (dwarf.Offset, bool) {
	for _, field := range entry.Field {
		if field.Attr == dwarf.AttrAbstractOrigin {
			switch value := field.Val.(type) {
			case dwarf.Offset:
				return value, true
			case int64:
				if value >= 0 {
					return dwarf.Offset(value), true
				}
			case uint64:
				return dwarf.Offset(value), true
			}
			return 0, false
		}
	}
	return 0, false
}

// dwarfSubprogramDeclKey resolves a declaration file and line through the unit file table.
func dwarfSubprogramDeclKey(entry *dwarf.Entry, files []*dwarf.LineFile) (string, bool) {
	var declFile, declLine int64
	hasDeclFile := false
	for _, field := range entry.Field {
		switch field.Attr {
		case dwarf.AttrDeclFile:
			if v, ok := field.Val.(int64); ok {
				declFile = v
				hasDeclFile = true
			}
		case dwarf.AttrDeclLine:
			if v, ok := field.Val.(int64); ok {
				declLine = v
			}
		}
	}
	if !hasDeclFile || declFile < 0 || declFile >= int64(len(files)) ||
		files[declFile] == nil || declLine <= 0 {
		return empty, false
	}
	return files[declFile].Name + colon + strconv.FormatInt(declLine, 10), true
}

// dwarfSubprogramKey follows a bounded origin chain until it finds a declaration position.
func dwarfSubprogramKey(info *dwarfSubprogramInfo,
	byOffset map[dwarf.Offset]*dwarfSubprogramInfo) (string, bool) {
	for range 16 {
		if key, ok := dwarfSubprogramDeclKey(info.entry, info.files); ok {
			return key, true
		}
		origin, ok := dwarfSubprogramOrigin(info.entry)
		if !ok {
			return empty, false
		}
		info = byOffset[origin]
		if info == nil {
			return empty, false
		}
	}
	return empty, false
}

// dwarfSubprogramInputs follows abstract origins so names and type identity come from the same declaration.
// It reports false when the chain cannot be resolved within the same bound dwarfSubprogramKey uses.
//
// Following the origin unconditionally stays consistent with dwarfSubprogramKey, which prefers
// the entry's own declaration position: a subprogram that carries an abstract origin has no
// declaration position of its own in Go's DWARF output, so both walks settle on the same entry.
// A toolchain that emitted both attributes would key the subprogram from one declaration and
// take its names from another; that shape does not occur today.
func dwarfSubprogramInputs(info *dwarfSubprogramInfo,
	byOffset map[dwarf.Offset]*dwarfSubprogramInfo) ([]string, dwarf.Offset, bool) {
	for range 16 {
		origin, ok := dwarfSubprogramOrigin(info.entry)
		if !ok {
			return info.names, info.firstType, true
		}
		info = byOffset[origin]
		if info == nil {
			return nil, 0, false
		}
	}
	return nil, 0, false
}

// buildDWARFIndexFromData parses an already loaded DWARF data set. Keeping the
// container-specific executable lookup separate allows the index builder to
// consume loaded debug data without depending on executable build flags.
//
// A non-nil error means the DWARF stream is truncated or malformed. The partial
// index built so far is discarded: a silently shortened name table would turn a
// read failure into a misleading parameter-count error.
func buildDWARFIndexFromData(data *dwarf.Data,
	targets map[string]struct{}) (map[string]dwarfParamNames, error) {
	if data == nil {
		return nil, nil
	}

	index := make(map[string]dwarfParamNames, len(targets))
	var infos []*dwarfSubprogramInfo
	var err error
	if targets == nil {
		infos, err = collectDWARFSubprogramInfos(data, nil)
	} else {
		targetFiles := make(map[string]struct{})
		for key := range targets {
			if separator := strings.LastIndexByte(key, ':'); separator >= 0 {
				targetFiles[key[:separator]] = struct{}{}
			}
		}
		var needed map[dwarf.Offset]struct{}
		var origins map[dwarf.Offset]dwarf.Offset
		needed, origins, err = scanDWARFTargetOrigins(data, targetFiles)
		if err != nil {
			return nil, err
		}
		for range 15 {
			changed := false
			for offset, origin := range origins {
				if _, ok := needed[offset]; !ok {
					continue
				}
				if _, ok := needed[origin]; !ok {
					needed[origin] = struct{}{}
					changed = true
				}
			}
			if !changed {
				break
			}
		}
		infos, err = collectDWARFSubprogramInfos(data, needed)
	}
	if err != nil {
		return nil, err
	}

	byOffset := make(map[dwarf.Offset]*dwarfSubprogramInfo, len(infos))
	for _, info := range infos {
		byOffset[info.entry.Offset] = info
	}
	typeReader := data.Reader()
	for _, info := range infos {
		key, ok := dwarfSubprogramKey(info, byOffset)
		if !ok {
			continue
		}
		if targets != nil {
			if _, ok := targets[key]; !ok {
				continue
			}
		}
		names, firstTypeOffset, resolved := dwarfSubprogramInputs(info, byOffset)
		if !resolved {
			// An unresolvable origin chain could take names from a different
			// declaration than the key. Skip the subprogram like an unresolvable
			// key. This keeps an empty name list from poisoning a shared source
			// position.
			continue
		}
		var firstType string
		if firstTypeOffset != 0 {
			// Read only the type's name, without decoding its potentially recursive structure.
			typeReader.Seek(firstTypeOffset)
			entry, typeErr := typeReader.Next()
			if typeErr != nil {
				return nil, typeErr
			}
			if entry == nil {
				return nil, fmt.Errorf("gbl: DWARF type reference at offset %d has no entry", firstTypeOffset)
			}
			firstType, _ = entry.Val(dwarf.AttrName).(string)
		}
		if existing, exists := index[key]; exists {
			if !existing.ambiguous && !slices.Equal(existing.names, names) {
				index[key] = dwarfParamNames{ambiguous: true}
			} else if existing.firstType != firstType {
				// Type ambiguity must not invalidate otherwise identical parameter names.
				existing.firstType = empty
				index[key] = existing
			}
		} else {
			index[key] = dwarfParamNames{names: names, firstType: firstType}
		}
	}

	return index, nil
}

// scanDWARFTargetOrigins collects subprograms from units containing target files and records cross-unit origins.
func scanDWARFTargetOrigins(
	data *dwarf.Data, targetFiles map[string]struct{},
) (map[dwarf.Offset]struct{}, map[dwarf.Offset]dwarf.Offset, error) {
	needed := make(map[dwarf.Offset]struct{})
	origins := make(map[dwarf.Offset]dwarf.Offset)
	reader := data.Reader()
	var files []*dwarf.LineFile
	targetUnit := false

	for {
		// Reader.Next reports a clean end of data as (nil, nil) and a truncated
		// stream as a non-nil error, so only the latter aborts the scan.
		entry, err := reader.Next()
		if err != nil {
			return nil, nil, err
		}
		if entry == nil {
			break
		}
		if entry.Tag == 0 {
			continue
		}
		switch entry.Tag {
		case dwarf.TagCompileUnit:
			files = nil
			if lr, lErr := data.LineReader(entry); lErr == nil && lr != nil {
				files = lr.Files()
			}
			targetUnit = false
			for _, file := range files {
				if file == nil {
					continue
				}
				if _, ok := targetFiles[file.Name]; ok {
					targetUnit = true
					break
				}
			}
		case dwarf.TagSubprogram:
			if targetUnit {
				needed[entry.Offset] = struct{}{}
			}
			if origin, ok := dwarfSubprogramOrigin(entry); ok && origin != 0 {
				origins[entry.Offset] = origin
			}
		}
	}
	return needed, origins, nil
}

// collectDWARFSubprogramInfos retains input names and the first type only for needed offsets.
// A nil needed set collects the complete index.
func collectDWARFSubprogramInfos(
	data *dwarf.Data, needed map[dwarf.Offset]struct{},
) ([]*dwarfSubprogramInfo, error) {
	reader := data.Reader()
	var unit *dwarf.Entry
	var files []*dwarf.LineFile
	filesLoaded := false
	var infos []*dwarfSubprogramInfo
	var current *dwarfSubprogramInfo
	var depth, subprogramDepth int

	for {
		// Reader.Next reports a clean end of data as (nil, nil); a non-nil error
		// means the stream is truncated, and the partial index must be dropped.
		entry, err := reader.Next()
		if err != nil {
			return nil, err
		}
		if entry == nil {
			break
		}
		if entry.Tag == 0 {
			depth--
			continue
		}
		switch entry.Tag {
		case dwarf.TagCompileUnit:
			current = nil
			unit = entry
			files = nil
			filesLoaded = false
		case dwarf.TagSubprogram:
			current = nil
			keep := needed == nil
			if !keep {
				_, keep = needed[entry.Offset]
			}
			if keep {
				// The file table is decoded only for units that own a retained
				// subprogram: declaration attributes are the only consumer, so units
				// this pass keeps nothing from never pay for their line program.
				if !filesLoaded && unit != nil {
					if lr, lErr := data.LineReader(unit); lErr == nil && lr != nil {
						files = lr.Files()
					}
					filesLoaded = true
				}
				current = &dwarfSubprogramInfo{entry: entry, files: files}
				infos = append(infos, current)
			}
			subprogramDepth = depth
		case dwarf.TagFormalParameter:
			if current != nil && depth == subprogramDepth+1 {
				var name string
				output := false
				for _, field := range entry.Field {
					switch field.Attr {
					case dwarf.AttrName:
						if v, ok := field.Val.(string); ok {
							name = v
						}
					case dwarf.AttrVarParam:
						if v, ok := field.Val.(bool); ok {
							output = v
						}
					}
				}
				if !output && !strings.HasPrefix(name, "~r") {
					if len(current.names) == 0 {
						current.firstType, _ = entry.Val(dwarf.AttrType).(dwarf.Offset)
					}
					if name == empty || name == "_" || strings.HasPrefix(name, "~p") {
						name = empty
					}
					current.names = append(current.names, name)
				}
			}
		}
		if entry.Children {
			depth++
		}
	}
	return infos, nil
}

// dwarfFile is the shape the three platform container formats share: pe.File,
// elf.File and macho.File all expose exactly these two methods. Wrapping their
// openers in it lets openSelfDWARF try each format in one loop.
type dwarfFile interface {
	// DWARF loads debug information from the open container.
	DWARF() (*dwarf.Data, error)
	// Close releases the open container and its owned resources.
	Close() error
}

// dwarfOpener opens one platform container format and returns it as a
// dwarfFile; openSelfDWARF tries each opener in turn.
type dwarfOpener func(string) (dwarfFile, error)

// fatMachOFile keeps the universal container alive while its selected slice is
// read; the slice itself does not own the underlying file descriptor.
type fatMachOFile struct {
	// File is the selected architecture slice.
	*macho.File
	// fat owns the universal container that keeps the selected slice alive.
	fat *macho.FatFile
}

// Close releases both the selected slice and its universal container.
func (f *fatMachOFile) Close() error {
	_ = f.File.Close()
	return f.fat.Close()
}

// openMachO opens a Mach-O executable using the current process architecture.
func openMachO(path string) (dwarfFile, error) {
	return openMachOForArch(path, runtime.GOARCH)
}

// openMachOForArch opens a thin executable or selects the requested universal slice.
func openMachOForArch(path, arch string) (dwarfFile, error) {
	thin, thinErr := macho.Open(path)
	if thinErr == nil {
		return thin, nil
	}
	fat, err := macho.OpenFat(path)
	if err != nil {
		return nil, thinErr
	}
	cpu, ok := machoCPUForArch(arch)
	if !ok {
		_ = fat.Close()
		return nil, fmt.Errorf("gbl: unsupported Mach-O architecture %s", arch)
	}
	sliceIndex, ok := selectMachOArchIndex(fat.Arches, cpu)
	if !ok {
		_ = fat.Close()
		return nil, fmt.Errorf("gbl: universal Mach-O has no %s slice", arch)
	}
	return &fatMachOFile{File: fat.Arches[sliceIndex].File, fat: fat}, nil
}

// selectMachOArchIndex prefers the ordinary CPU slice over variants such as arm64e.
func selectMachOArchIndex(arches []macho.FatArch, cpu macho.Cpu) (int, bool) {
	ordinary := uint32(0)
	if cpu == macho.CpuAmd64 || cpu == macho.Cpu386 {
		ordinary = 3
	}
	// CPU_SUBTYPE_MASK reserves the high byte for capabilities, not the base subtype.
	for index, candidate := range arches {
		if candidate.Cpu == cpu && candidate.SubCpu&^uint32(0xff000000) == ordinary {
			return index, true
		}
	}
	for index, candidate := range arches {
		if candidate.Cpu == cpu {
			return index, true
		}
	}
	return 0, false
}

// machoCPUForArch maps a Go architecture to the corresponding Mach-O CPU identifier.
func machoCPUForArch(arch string) (macho.Cpu, bool) {
	switch arch {
	case "amd64":
		return macho.CpuAmd64, true
	case "arm64":
		return macho.CpuArm64, true
	case "386":
		return macho.Cpu386, true
	case "arm":
		return macho.CpuArm, true
	default:
		return 0, false
	}
}

// isDwarfFormatMismatch reports whether err means the file simply is not the
// probed executable container format. Those misses are expected because one path
// is tried as PE, ELF and Mach-O in turn; every other open error (permissions,
// I/O) is worth surfacing.
func isDwarfFormatMismatch(err error) bool {
	// A file shorter than the container header fails with EOF before the magic
	// can be checked; it cannot be a supported executable image either.
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	var peErr *pe.FormatError
	var elfErr *elf.FormatError
	var machoErr *macho.FormatError
	return errors.As(err, &peErr) || errors.As(err, &elfErr) || errors.As(err, &machoErr)
}

// openSelfDWARF reads the DWARF section from the executable at path, trying each
// platform format. The debug sections are loaded into memory by the call, so
// closing the file afterward is safe.
//
// It returns nil data with a nil error when no container format matches. It
// returns nil data with an error when the path cannot be opened for a non-format
// reason, or when a matched container has no readable DWARF data (for example,
// a binary built with -w / -s). The caller passes that error into the startup
// diagnostic instead of reporting every failure as missing DWARF.
func openSelfDWARF(path string) (*dwarf.Data, error) {
	openers := []dwarfOpener{
		func(p string) (dwarfFile, error) { return pe.Open(p) },
		func(p string) (dwarfFile, error) { return elf.Open(p) },
		func(p string) (dwarfFile, error) { return openMachO(p) },
	}
	var firstErr error
	for _, open := range openers {
		f, err := open(path)
		if err != nil {
			if !isDwarfFormatMismatch(err) && firstErr == nil {
				firstErr = err
			}
			continue
		}
		data, dErr := f.DWARF()
		_ = f.Close()
		if dErr != nil {
			// The container matched but has no readable DWARF data.
			return nil, dErr
		}
		return data, nil
	}
	return nil, firstErr
}
