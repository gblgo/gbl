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

// dwarfParamNames records one source position. Duplicate positions are marked
// ambiguous instead of allowing the later function to overwrite the earlier one.
type dwarfParamNames struct {
	// names holds input parameter slots in declaration order.
	names []string
	// ambiguous marks duplicate source positions with different signatures.
	ambiguous bool
}

// Parameter names are recovered from DWARF in the running binary, keyed by the
// source position the runtime reports for each function as file:line. This is
// the production half of name binding. The Go compiler discards parameter names
// from the runtime type metadata. It still emits them into the binary DWARF
// section by default, and -trimpath does not strip that section. So even a
// sourceless production binary — a multi-stage image, a bare executable — carries
// every function parameter name. The section also records each declaration file
// and line, so a handler is matched to its DWARF entry by the SAME position key
// the disk parser uses. Position keys also resolve closures and func literals,
// and are immune to the merging and renaming of identical literals introduced in
// Go 1.27.
//
// A nil index means the binary has no usable DWARF. This happens most commonly
// when linker flags -w or -s strip debug information. The caller treats nil as
// an unrecoverable name set and fails startup for a handler that binds by
// name, pointing the user at struct binding instead.
//
// Only input parameters are retained. Go marks result pseudo-parameters with
// AttrVarParam and usually names them ~r0; unnamed or blank inputs use synthetic
// ~pN names or no name at all. Those inputs become empty slots rather
// than being dropped, so later names never shift left. The caller verifies that
// the resulting input count exactly matches the reflected handler signature.
// osExecutable and selfDWARFLoader isolate the system lookups so tests can
// exercise unavailable executable, missing DWARF and loaded-data outcomes.
var (
	// osExecutable resolves the running binary path.
	osExecutable = os.Executable
	// selfDWARFLoader opens DWARF data from an executable path. A nil error with
	// nil data means the path is not a supported executable container; any other
	// error reports an unexpected read failure.
	selfDWARFLoader = openSelfDWARF
)

// buildDWARFIndexFor emits only target positions when targets is non-nil. Its
// first pass scans every compilation unit to find targets and build the cross-unit
// AbstractOrigin graph; only subprograms needed by that graph retain parameter
// metadata for the second pass. A nil target set requests the full index.
//
// The error reports an environment or DWARF read failure; nil data with a nil
// error means the binary simply carries no readable DWARF. Route generation
// passes the error into its startup diagnostic so the real cause is not hidden
// behind the generic stripped-DWARF message.
func buildDWARFIndexFor(targets map[string]struct{}) (map[string]dwarfParamNames, error) {
	exe, err := osExecutable()
	if err != nil {
		return nil, err
	}
	data, err := selfDWARFLoader(exe)
	if data == nil {
		return nil, err
	}
	return buildDWARFIndexFromData(data, targets)
}

// dwarfSubprogramInfo retains the declaration context and direct input names of
// one subprogram until forward AbstractOrigin references can be resolved.
type dwarfSubprogramInfo struct {
	// entry identifies the subprogram and its declaration attributes.
	entry *dwarf.Entry
	// files is the compilation-unit file table used by declaration attributes.
	files []*dwarf.LineFile
	// names stores direct input parameter slots in declaration order.
	names []string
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

// dwarfSubprogramNames follows a bounded origin chain to the direct input names.
func dwarfSubprogramNames(info *dwarfSubprogramInfo,
	byOffset map[dwarf.Offset]*dwarfSubprogramInfo) []string {
	for range 16 {
		origin, ok := dwarfSubprogramOrigin(info.entry)
		if !ok {
			return info.names
		}
		info = byOffset[origin]
		if info == nil {
			return nil
		}
	}
	return nil
}

// buildDWARFIndexFromData parses an already loaded DWARF data set. Keeping the
// container-specific executable lookup separate lets callers and tests supply
// debug data directly without depending on build flags of the running test binary.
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
		names := dwarfSubprogramNames(info, byOffset)
		if existing, exists := index[key]; exists {
			if !existing.ambiguous && !slices.Equal(existing.names, names) {
				index[key] = dwarfParamNames{ambiguous: true}
			}
		} else {
			index[key] = dwarfParamNames{names: names}
		}
	}

	return index, nil
}

// scanDWARFTargetOrigins records target subprogram offsets and the abstract-origin
// graph without retaining unrelated parameter names.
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

// collectDWARFSubprogramInfos retains direct input names only for needed offsets.
// A nil needed set collects the complete index.
func collectDWARFSubprogramInfos(
	data *dwarf.Data, needed map[dwarf.Offset]struct{},
) ([]*dwarfSubprogramInfo, error) {
	reader := data.Reader()
	var files []*dwarf.LineFile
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
			files = nil
			if lr, lErr := data.LineReader(entry); lErr == nil && lr != nil {
				files = lr.Files()
			}
		case dwarf.TagSubprogram:
			current = nil
			if needed == nil {
				current = &dwarfSubprogramInfo{entry: entry, files: files}
				infos = append(infos, current)
			} else if _, ok := needed[entry.Offset]; ok {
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
	for index, candidate := range arches {
		if candidate.Cpu == cpu && candidate.SubCpu == 0 {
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
// It returns nil data with a nil error when no container format matches, and a
// nil data with an error when the path cannot be opened for a non-format reason
// or when a matched container has no readable DWARF data (for example, a binary
// built with -w / -s). The caller passes that error into the startup diagnostic
// instead of reporting every failure as missing DWARF.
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
