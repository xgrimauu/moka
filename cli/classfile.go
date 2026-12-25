package main

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
)

const (
	classMagic    = 0xCAFEBABE
	accPublic     = 0x0001
	accPrivate    = 0x0002
	accStatic     = 0x0008
	accBridge     = 0x0040
	accInterface  = 0x0200
	accAbstract   = 0x0400
	accSynthetic  = 0x1000
	accAnnotation = 0x2000
	accModule     = 0x8000
)

type MainCandidate struct {
	ClassName  string `json:"class_name"`
	SimpleName string `json:"simple_name"`
	Rank       int    `json:"rank"`
	Nested     bool   `json:"nested"`
}

type TestMethod struct {
	ClassName   string `json:"class_name"`
	SimpleName  string `json:"simple_name"`
	PackageName string `json:"package_name"`
	MethodName  string `json:"method_name"`
	IsStatic    bool   `json:"is_static"`
}

type parsedTestMethod struct {
	Name     string
	IsStatic bool
}

type classInfo struct {
	BinaryName        string
	SuperName         string
	MajorVersion      uint16
	MainRank          int
	UsesReflection    bool
	IsConcreteClass   bool
	IsAnnotation      bool
	TestMethods       []parsedTestMethod
	ClassAnnotations  []string
	FieldAnnotations  []string
	MethodAnnotations []string
	HasInterfaces     bool
	AnnotatedMethods  []annotatedMethod
}

type annotatedMethod struct {
	name, descriptor string
	simpleTest       bool
}

type byteReader struct {
	data []byte
	pos  int
}

func (reader *byteReader) u1() (byte, error) {
	if reader.pos+1 > len(reader.data) {
		return 0, errors.New("unexpected end of class file")
	}
	value := reader.data[reader.pos]
	reader.pos++
	return value, nil
}

func (reader *byteReader) u2() (uint16, error) {
	if reader.pos+2 > len(reader.data) {
		return 0, errors.New("unexpected end of class file")
	}
	value := binary.BigEndian.Uint16(reader.data[reader.pos : reader.pos+2])
	reader.pos += 2
	return value, nil
}

func (reader *byteReader) u4() (uint32, error) {
	if reader.pos+4 > len(reader.data) {
		return 0, errors.New("unexpected end of class file")
	}
	value := binary.BigEndian.Uint32(reader.data[reader.pos : reader.pos+4])
	reader.pos += 4
	return value, nil
}

func (reader *byteReader) skip(count int) error {
	if count < 0 || reader.pos+count > len(reader.data) {
		return errors.New("unexpected end of class file")
	}
	reader.pos += count
	return nil
}

func (reader *byteReader) bytes(count int) ([]byte, error) {
	if count < 0 || reader.pos+count > len(reader.data) {
		return nil, errors.New("unexpected end of class file")
	}
	slice := reader.data[reader.pos : reader.pos+count]
	reader.pos += count
	return slice, nil
}

type classABIInfo struct {
	BinaryName     string
	Public         bool
	SourceFile     string
	ABIHash        string
	AnnotationHash string
	Refs           []string
	// Constants maps each non-private field with a ConstantValue attribute to its flags, descriptor and value.
	Constants map[string]string
	// Hierarchy holds the access flags (as declared, for a nested class), superclass and interfaces:
	// with Constants, what decides which constant a name such as Sub.N resolves to and who may use it.
	Hierarchy string
	// Supers lists the superclass and the interfaces.
	Supers []string
}

type constPool struct {
	utf8      []string
	classIdx  []uint16
	stringIdx []uint16
	consts    []string
	ntDescIdx []uint16
	moduleIdx []uint16
}

func (pool *constPool) utf8At(index uint16) string {
	if int(index) < len(pool.utf8) {
		return pool.utf8[index]
	}
	return ""
}

func (pool *constPool) className(index uint16) string {
	if int(index) >= len(pool.classIdx) {
		return ""
	}
	return strings.ReplaceAll(pool.utf8At(pool.classIdx[index]), "/", ".")
}

func (pool *constPool) moduleName(index uint16) string {
	if int(index) >= len(pool.moduleIdx) {
		return ""
	}
	return pool.utf8At(pool.moduleIdx[index])
}

func (pool *constPool) constValue(index uint16) string {
	if int(index) < len(pool.consts) && pool.consts[index] != "" {
		return pool.consts[index]
	}
	if int(index) < len(pool.stringIdx) && pool.stringIdx[index] != 0 {
		return "S:" + pool.utf8At(pool.stringIdx[index])
	}
	if int(index) < len(pool.utf8) && pool.utf8[index] != "" {
		return "U:" + pool.utf8[index]
	}
	return ""
}

func (pool *constPool) usesReflection() bool {
	for _, nameIndex := range pool.classIdx {
		if nameIndex > 0 && strings.HasPrefix(pool.utf8At(nameIndex), "java/lang/reflect/") {
			return true
		}
	}
	for _, descIndex := range pool.ntDescIdx {
		if descIndex > 0 && strings.Contains(pool.utf8At(descIndex), "Ljava/lang/reflect/") {
			return true
		}
	}
	return false
}

func readClassHeader(reader *byteReader, includeConsts bool) (uint16, constPool, error) {
	magic, err := reader.u4()
	if err != nil {
		return 0, constPool{}, err
	}
	if magic != classMagic {
		return 0, constPool{}, fmt.Errorf("invalid class file magic: 0x%08x", magic)
	}
	if err := reader.skip(2); err != nil { // minor_version
		return 0, constPool{}, err
	}
	majorVersion, err := reader.u2()
	if err != nil {
		return 0, constPool{}, err
	}
	poolCount, err := reader.u2()
	if err != nil {
		return 0, constPool{}, err
	}
	if poolCount == 0 {
		return 0, constPool{}, errors.New("invalid constant pool count 0")
	}

	pool := constPool{
		utf8:     make([]string, poolCount),
		classIdx: make([]uint16, poolCount),
	}
	if includeConsts {
		pool.stringIdx = make([]uint16, poolCount)
		pool.consts = make([]string, poolCount)
	}

	for i := 1; i < int(poolCount); i++ {
		tag, err := reader.u1()
		if err != nil {
			return 0, constPool{}, err
		}
		switch tag {
		case 1: // CONSTANT_Utf8
			length, err := reader.u2()
			if err != nil {
				return 0, constPool{}, err
			}
			raw, err := reader.bytes(int(length))
			if err != nil {
				return 0, constPool{}, err
			}
			pool.utf8[i] = string(raw)
		case 3: // CONSTANT_Integer
			if includeConsts {
				value, err := reader.u4()
				if err != nil {
					return 0, constPool{}, err
				}
				pool.consts[i] = "I:" + strconv.FormatInt(int64(int32(value)), 10)
			} else if err := reader.skip(4); err != nil {
				return 0, constPool{}, err
			}
		case 4: // CONSTANT_Float
			if includeConsts {
				bits, err := reader.u4()
				if err != nil {
					return 0, constPool{}, err
				}
				pool.consts[i] = fmt.Sprintf("F:%08x", bits)
			} else if err := reader.skip(4); err != nil {
				return 0, constPool{}, err
			}
		case 5: // CONSTANT_Long
			if includeConsts {
				high, err := reader.u4()
				if err != nil {
					return 0, constPool{}, err
				}
				low, err := reader.u4()
				if err != nil {
					return 0, constPool{}, err
				}
				value := (int64(high) << 32) | int64(low)
				pool.consts[i] = "J:" + strconv.FormatInt(value, 10)
			} else if err := reader.skip(8); err != nil {
				return 0, constPool{}, err
			}
			i++
		case 6: // CONSTANT_Double
			if includeConsts {
				high, err := reader.u4()
				if err != nil {
					return 0, constPool{}, err
				}
				low, err := reader.u4()
				if err != nil {
					return 0, constPool{}, err
				}
				pool.consts[i] = fmt.Sprintf("D:%08x%08x", high, low)
			} else if err := reader.skip(8); err != nil {
				return 0, constPool{}, err
			}
			i++
		case 7: // CONSTANT_Class
			nameIndex, err := reader.u2()
			if err != nil {
				return 0, constPool{}, err
			}
			pool.classIdx[i] = nameIndex
		case 8: // CONSTANT_String
			if includeConsts {
				stringIndex, err := reader.u2()
				if err != nil {
					return 0, constPool{}, err
				}
				pool.stringIdx[i] = stringIndex
			} else if err := reader.skip(2); err != nil {
				return 0, constPool{}, err
			}
		case 9, 10, 11, 17, 18:
			if err := reader.skip(4); err != nil {
				return 0, constPool{}, err
			}
		case 12: // CONSTANT_NameAndType
			if err := reader.skip(2); err != nil {
				return 0, constPool{}, err
			}
			descIndex, err := reader.u2()
			if err != nil {
				return 0, constPool{}, err
			}
			pool.ntDescIdx = append(pool.ntDescIdx, descIndex)
		case 15: // CONSTANT_MethodHandle
			if err := reader.skip(3); err != nil {
				return 0, constPool{}, err
			}
		case 19: // CONSTANT_Module
			nameIndex, err := reader.u2()
			if err != nil {
				return 0, constPool{}, err
			}
			if pool.moduleIdx == nil {
				pool.moduleIdx = make([]uint16, poolCount)
			}
			pool.moduleIdx[i] = nameIndex
		case 16, 20:
			if err := reader.skip(2); err != nil {
				return 0, constPool{}, err
			}
		default:
			return 0, constPool{}, fmt.Errorf("unknown constant pool tag %d at index %d", tag, i)
		}
	}

	return majorVersion, pool, nil
}

// parseModuleName returns the name of the module a module-info.class declares.
func parseModuleName(data []byte) (string, error) {
	reader := byteReader{data: data}
	_, pool, err := readClassHeader(&reader, false)
	if err != nil {
		return "", err
	}
	if err := reader.skip(6); err != nil { // access_flags, this_class, super_class
		return "", err
	}
	interfaceCount, err := reader.u2()
	if err != nil {
		return "", err
	}
	if err := reader.skip(2 * int(interfaceCount)); err != nil {
		return "", err
	}
	for range 2 { // fields, then methods
		memberCount, err := reader.u2()
		if err != nil {
			return "", err
		}
		for range memberCount {
			if err := reader.skip(6); err != nil { // access_flags, name_index, descriptor_index
				return "", err
			}
			if err := forEachAttribute(&reader, &pool, func(string, []byte) {}); err != nil {
				return "", err
			}
		}
	}
	var name string
	err = forEachAttribute(&reader, &pool, func(attrName string, attrBytes []byte) {
		if attrName == "Module" && len(attrBytes) >= 2 {
			name = pool.moduleName(binary.BigEndian.Uint16(attrBytes))
		}
	})
	if err == nil && name == "" {
		err = errors.New("no Module attribute")
	}
	return name, err
}

func forEachAttribute(reader *byteReader, pool *constPool, fn func(name string, attrBytes []byte)) error {
	count, err := reader.u2()
	if err != nil {
		return err
	}
	for i := 0; i < int(count); i++ {
		nameIndex, err := reader.u2()
		if err != nil {
			return err
		}
		length, err := reader.u4()
		if err != nil {
			return err
		}
		attrBytes, err := reader.bytes(int(length))
		if err != nil {
			return err
		}
		fn(pool.utf8At(nameIndex), attrBytes)
	}
	return nil
}

func parseClassABI(data []byte) (classABIInfo, error) {
	reader := byteReader{data: data}
	_, pool, err := readClassHeader(&reader, true)
	if err != nil {
		return classABIInfo{}, err
	}

	refsSet := make(map[string]struct{})
	addClassRef := func(internalName string) {
		for strings.HasPrefix(internalName, "[") {
			internalName = internalName[1:]
		}
		if strings.HasPrefix(internalName, "L") && strings.HasSuffix(internalName, ";") {
			internalName = internalName[1 : len(internalName)-1]
		}
		if internalName == "" || len(internalName) == 1 {
			return
		}
		refsSet[strings.ReplaceAll(internalName, "/", ".")] = struct{}{}
	}
	for _, nameIndex := range pool.classIdx {
		if nameIndex != 0 {
			addClassRef(pool.utf8At(nameIndex))
		}
	}
	for _, descIndex := range pool.ntDescIdx {
		extractDescriptorRefs(pool.utf8At(descIndex), refsSet)
	}

	classFlags, err := reader.u2()
	if err != nil {
		return classABIInfo{}, err
	}
	thisClass, err := reader.u2()
	if err != nil {
		return classABIInfo{}, err
	}
	binaryName := pool.className(thisClass)
	if binaryName == "" {
		return classABIInfo{}, fmt.Errorf("invalid this_class index %d", thisClass)
	}
	superClass, err := reader.u2()
	if err != nil {
		return classABIInfo{}, err
	}
	superName := ""
	if superClass != 0 {
		superName = pool.className(superClass)
	}

	interfaceCount, err := reader.u2()
	if err != nil {
		return classABIInfo{}, err
	}
	interfaces := make([]string, 0, interfaceCount)
	for i := 0; i < int(interfaceCount); i++ {
		ifaceIndex, err := reader.u2()
		if err != nil {
			return classABIInfo{}, err
		}
		interfaces = append(interfaces, pool.className(ifaceIndex))
	}

	var allAnnotations []string

	// Fields.
	fieldCount, err := reader.u2()
	if err != nil {
		return classABIInfo{}, err
	}
	var fieldABIs []string
	var constants map[string]string
	for i := 0; i < int(fieldCount); i++ {
		fieldFlags, err := reader.u2()
		if err != nil {
			return classABIInfo{}, err
		}
		fieldNameIndex, err := reader.u2()
		if err != nil {
			return classABIInfo{}, err
		}
		fieldDescIndex, err := reader.u2()
		if err != nil {
			return classABIInfo{}, err
		}
		fieldName := pool.utf8At(fieldNameIndex)
		fieldDesc := pool.utf8At(fieldDescIndex)
		extractDescriptorRefs(fieldDesc, refsSet)

		var fieldSignature, fieldConstValue string
		var fieldAnnotations []string
		err = forEachAttribute(&reader, &pool, func(attrName string, attrBytes []byte) {
			switch attrName {
			case "ConstantValue":
				if len(attrBytes) == 2 {
					fieldConstValue = pool.constValue(binary.BigEndian.Uint16(attrBytes))
				}
			case "Signature":
				if len(attrBytes) == 2 {
					fieldSignature = pool.utf8At(binary.BigEndian.Uint16(attrBytes))
					extractDescriptorRefs(fieldSignature, refsSet)
				}
			case "RuntimeVisibleAnnotations", "RuntimeInvisibleAnnotations":
				annotations, err := decodeAnnotationsAttr(attrBytes, &pool, refsSet)
				if err == nil {
					for _, annotation := range annotations {
						fieldAnnotations = append(fieldAnnotations, attrName+":"+annotation)
						allAnnotations = append(allAnnotations, "F:"+fieldName+":"+attrName+":"+annotation)
					}
				}
			}
		})
		if err != nil {
			return classABIInfo{}, err
		}

		if fieldFlags&accPrivate != 0 {
			// A private field can hide an accessible inherited field. Its
			// name affects lookup, but its value is still an implementation detail.
			fieldABIs = append(fieldABIs, "private:"+fieldName)
			continue
		}
		if fieldConstValue != "" {
			if constants == nil {
				constants = make(map[string]string)
			}
			constants[fieldName] = fmt.Sprintf("%d:%s:%s", fieldFlags, fieldDesc, fieldConstValue)
		}
		sort.Strings(fieldAnnotations)
		fieldABIs = append(fieldABIs, fmt.Sprintf("F:%d:%s:%s:%s:%s:%s", fieldFlags, fieldName, fieldDesc, fieldSignature, fieldConstValue, strings.Join(fieldAnnotations, ",")))
	}

	// Methods.
	methodCount, err := reader.u2()
	if err != nil {
		return classABIInfo{}, err
	}
	var methodABIs []string
	for i := 0; i < int(methodCount); i++ {
		methodFlags, err := reader.u2()
		if err != nil {
			return classABIInfo{}, err
		}
		methodNameIndex, err := reader.u2()
		if err != nil {
			return classABIInfo{}, err
		}
		methodDescIndex, err := reader.u2()
		if err != nil {
			return classABIInfo{}, err
		}
		methodName := pool.utf8At(methodNameIndex)
		methodDesc := pool.utf8At(methodDescIndex)
		extractDescriptorRefs(methodDesc, refsSet)

		var methodSignature, methodAnnotationDefault string
		var methodExceptions, methodParams, methodAnnotations []string
		err = forEachAttribute(&reader, &pool, func(attrName string, attrBytes []byte) {
			switch attrName {
			case "Signature":
				if len(attrBytes) == 2 {
					methodSignature = pool.utf8At(binary.BigEndian.Uint16(attrBytes))
					extractDescriptorRefs(methodSignature, refsSet)
				}
			case "Exceptions":
				attrReader := byteReader{data: attrBytes}
				if exceptionCount, err := attrReader.u2(); err == nil {
					for excIdx := 0; excIdx < int(exceptionCount); excIdx++ {
						if classIndex, err := attrReader.u2(); err == nil {
							exceptionClass := pool.className(classIndex)
							methodExceptions = append(methodExceptions, exceptionClass)
							refsSet[exceptionClass] = struct{}{}
						}
					}
				}
			case "MethodParameters":
				attrReader := byteReader{data: attrBytes}
				if paramCount, err := attrReader.u1(); err == nil {
					for paramIdx := 0; paramIdx < int(paramCount); paramIdx++ {
						paramNameIndex, nameErr := attrReader.u2()
						paramFlags, flagsErr := attrReader.u2()
						if nameErr != nil || flagsErr != nil {
							break
						}
						methodParams = append(methodParams, fmt.Sprintf("%s#%d", pool.utf8At(paramNameIndex), paramFlags))
					}
				}
			case "AnnotationDefault":
				attrReader := byteReader{data: attrBytes}
				if defaultValue, err := decodeElementValue(&attrReader, &pool, refsSet); err == nil {
					methodAnnotationDefault = defaultValue
				}
			case "RuntimeVisibleAnnotations", "RuntimeInvisibleAnnotations":
				annotations, err := decodeAnnotationsAttr(attrBytes, &pool, refsSet)
				if err == nil {
					for _, annotation := range annotations {
						methodAnnotations = append(methodAnnotations, attrName+":"+annotation)
						allAnnotations = append(allAnnotations, "M:"+methodName+methodDesc+":"+attrName+":"+annotation)
					}
				}
			case "RuntimeVisibleParameterAnnotations", "RuntimeInvisibleParameterAnnotations":
				attrReader := byteReader{data: attrBytes}
				if paramCount, err := attrReader.u1(); err == nil {
					for paramIdx := 0; paramIdx < int(paramCount); paramIdx++ {
						if annotationCount, err := attrReader.u2(); err == nil {
							for annIdx := 0; annIdx < int(annotationCount); annIdx++ {
								if annotation, err := decodeAnnotation(&attrReader, &pool, refsSet); err == nil {
									entry := fmt.Sprintf("%s[%d]:%s", attrName, paramIdx, annotation)
									methodAnnotations = append(methodAnnotations, entry)
									allAnnotations = append(allAnnotations, "M:"+methodName+methodDesc+":"+entry)
								}
							}
						}
					}
				}
			}
		})
		if err != nil {
			return classABIInfo{}, err
		}

		if methodFlags&accPrivate != 0 || methodName == "<clinit>" {
			continue
		}
		sort.Strings(methodExceptions)
		sort.Strings(methodAnnotations)
		methodABIs = append(methodABIs, fmt.Sprintf("M:%d:%s:%s:%s:%s:%s:%s:%s",
			methodFlags, methodName, methodDesc, methodSignature,
			strings.Join(methodExceptions, ","),
			strings.Join(methodParams, ","),
			methodAnnotationDefault,
			strings.Join(methodAnnotations, ","),
		))
	}

	// Class attributes.
	var sourceFile, classSignature string
	var classAnnotations, innerClasses, permittedSubclasses, recordComponents []string
	declaredFlags := classFlags
	err = forEachAttribute(&reader, &pool, func(attrName string, attrBytes []byte) {
		switch attrName {
		case "SourceFile":
			if len(attrBytes) == 2 {
				sourceFile = pool.utf8At(binary.BigEndian.Uint16(attrBytes))
			}
		case "Signature":
			if len(attrBytes) == 2 {
				classSignature = pool.utf8At(binary.BigEndian.Uint16(attrBytes))
				extractDescriptorRefs(classSignature, refsSet)
			}
		case "RuntimeVisibleAnnotations", "RuntimeInvisibleAnnotations":
			annotations, err := decodeAnnotationsAttr(attrBytes, &pool, refsSet)
			if err == nil {
				for _, annotation := range annotations {
					classAnnotations = append(classAnnotations, attrName+":"+annotation)
					allAnnotations = append(allAnnotations, "C:"+attrName+":"+annotation)
				}
			}
		case "InnerClasses":
			attrReader := byteReader{data: attrBytes}
			if innerCount, err := attrReader.u2(); err == nil {
				for j := 0; j < int(innerCount); j++ {
					innerIndex, innerErr := attrReader.u2()
					outerIndex, outerErr := attrReader.u2()
					nameIndex, nameErr := attrReader.u2()
					innerFlags, flagsErr := attrReader.u2()
					if innerErr != nil || outerErr != nil || nameErr != nil || flagsErr != nil {
						break
					}
					innerName := pool.className(innerIndex)
					if innerName == binaryName {
						declaredFlags = innerFlags
					}
					// Include only named, non-private inner classes declared on or equal to this class.
					if nameIndex == 0 || innerFlags&accPrivate != 0 {
						continue
					}
					outerName := ""
					if outerIndex != 0 {
						outerName = pool.className(outerIndex)
					}
					if innerName == binaryName || outerName == binaryName {
						innerClasses = append(innerClasses, fmt.Sprintf("%s:%s:%s:%d", innerName, outerName, pool.utf8At(nameIndex), innerFlags))
					}
				}
			}
		case "PermittedSubclasses":
			attrReader := byteReader{data: attrBytes}
			if subclassCount, err := attrReader.u2(); err == nil {
				for j := 0; j < int(subclassCount); j++ {
					if classIndex, err := attrReader.u2(); err == nil {
						subclassName := pool.className(classIndex)
						permittedSubclasses = append(permittedSubclasses, subclassName)
						refsSet[subclassName] = struct{}{}
					}
				}
			}
		case "Record":
			attrReader := byteReader{data: attrBytes}
			if componentCount, err := attrReader.u2(); err == nil {
				for j := 0; j < int(componentCount); j++ {
					compNameIndex, nameErr := attrReader.u2()
					compDescIndex, descErr := attrReader.u2()
					if nameErr != nil || descErr != nil {
						break
					}
					compName := pool.utf8At(compNameIndex)
					compDesc := pool.utf8At(compDescIndex)
					extractDescriptorRefs(compDesc, refsSet)
					var compSignature string
					var compAnnotations []string
					_ = forEachAttribute(&attrReader, &pool, func(compAttrName string, compAttrBytes []byte) {
						switch compAttrName {
						case "Signature":
							if len(compAttrBytes) == 2 {
								compSignature = pool.utf8At(binary.BigEndian.Uint16(compAttrBytes))
								extractDescriptorRefs(compSignature, refsSet)
							}
						case "RuntimeVisibleAnnotations", "RuntimeInvisibleAnnotations":
							if annotations, err := decodeAnnotationsAttr(compAttrBytes, &pool, refsSet); err == nil {
								for _, annotation := range annotations {
									compAnnotations = append(compAnnotations, compAttrName+":"+annotation)
									allAnnotations = append(allAnnotations, "R:"+compName+":"+compAttrName+":"+annotation)
								}
							}
						}
					})
					sort.Strings(compAnnotations)
					recordComponents = append(recordComponents, fmt.Sprintf("%s:%s:%s:%s", compName, compDesc, compSignature, strings.Join(compAnnotations, ",")))
				}
			}
		}
	})
	if err != nil {
		return classABIInfo{}, err
	}

	sort.Strings(fieldABIs)
	sort.Strings(methodABIs)
	sort.Strings(classAnnotations)
	sort.Strings(innerClasses)
	sort.Strings(permittedSubclasses)
	sort.Strings(allAnnotations)

	abiHasher := sha256.New()
	writeHashBytes(abiHasher, data[4:8]) // minor (including preview) and major version
	writeHashField(abiHasher, fmt.Sprintf("C:%d:%s:%s", classFlags, binaryName, superName))
	writeHashField(abiHasher, strings.Join(interfaces, ","))
	writeHashField(abiHasher, classSignature)
	writeHashField(abiHasher, strings.Join(classAnnotations, ";"))
	writeHashField(abiHasher, strings.Join(innerClasses, ";"))
	writeHashField(abiHasher, strings.Join(permittedSubclasses, ","))
	writeHashField(abiHasher, strings.Join(recordComponents, ";"))
	for _, fieldABI := range fieldABIs {
		writeHashField(abiHasher, fieldABI)
	}
	for _, methodABI := range methodABIs {
		writeHashField(abiHasher, methodABI)
	}

	annotationHasher := sha256.New()
	for _, annotation := range allAnnotations {
		annotationHasher.Write([]byte(annotation))
		annotationHasher.Write([]byte{0})
	}

	delete(refsSet, binaryName)
	refs := slices.Sorted(maps.Keys(refsSet))

	return classABIInfo{
		BinaryName:     binaryName,
		Public:         classFlags&accPublic != 0,
		SourceFile:     sourceFile,
		ABIHash:        hex.EncodeToString(abiHasher.Sum(nil)[:16]),
		AnnotationHash: hex.EncodeToString(annotationHasher.Sum(nil)[:16]),
		Refs:           refs,
		Constants:      constants,
		Hierarchy:      fmt.Sprintf("%d:%s:%s", declaredFlags, superName, strings.Join(interfaces, ",")),
		Supers:         append(interfaces, superName),
	}, nil
}

func decodeAnnotationsAttr(data []byte, pool *constPool, refs map[string]struct{}) ([]string, error) {
	reader := byteReader{data: data}
	count, err := reader.u2()
	if err != nil {
		return nil, err
	}
	annotations := make([]string, 0, count)
	for i := 0; i < int(count); i++ {
		annotation, err := decodeAnnotation(&reader, pool, refs)
		if err != nil {
			return nil, err
		}
		annotations = append(annotations, annotation)
	}
	sort.Strings(annotations)
	return annotations, nil
}

func decodeAnnotation(reader *byteReader, pool *constPool, refs map[string]struct{}) (string, error) {
	typeIndex, err := reader.u2()
	if err != nil {
		return "", err
	}
	typeDesc := ""
	if pool != nil {
		typeDesc = pool.utf8At(typeIndex)
		extractDescriptorRefs(typeDesc, refs)
	}
	pairs, err := decodeAnnotationPairs(reader, pool, refs)
	if err != nil {
		return "", err
	}
	if pool == nil {
		return "", nil
	}
	return "@" + typeDesc + "(" + strings.Join(pairs, ",") + ")", nil
}

func decodeAnnotationPairs(reader *byteReader, pool *constPool, refs map[string]struct{}) ([]string, error) {
	numPairs, err := reader.u2()
	if err != nil {
		return nil, err
	}
	var pairs []string
	if pool != nil {
		pairs = make([]string, 0, numPairs)
	}
	for i := 0; i < int(numPairs); i++ {
		nameIndex, err := reader.u2()
		if err != nil {
			return nil, err
		}
		value, err := decodeElementValue(reader, pool, refs)
		if err != nil {
			return nil, err
		}
		if pool != nil {
			pairs = append(pairs, pool.utf8At(nameIndex)+"="+value)
		}
	}
	if pool != nil {
		sort.Strings(pairs)
	}
	return pairs, nil
}

func decodeElementValue(reader *byteReader, pool *constPool, refs map[string]struct{}) (string, error) {
	tag, err := reader.u1()
	if err != nil {
		return "", err
	}
	switch tag {
	case 'B', 'C', 'D', 'F', 'I', 'J', 'S', 'Z', 's':
		constIndex, err := reader.u2()
		if err != nil {
			return "", err
		}
		if pool == nil {
			return "", nil
		}
		return string(tag) + ":" + pool.constValue(constIndex), nil
	case 'e':
		typeIndex, err := reader.u2()
		if err != nil {
			return "", err
		}
		constNameIndex, err := reader.u2()
		if err != nil {
			return "", err
		}
		if pool == nil {
			return "", nil
		}
		typeDesc := pool.utf8At(typeIndex)
		extractDescriptorRefs(typeDesc, refs)
		return "e:" + typeDesc + "." + pool.utf8At(constNameIndex), nil
	case 'c':
		classInfoIndex, err := reader.u2()
		if err != nil {
			return "", err
		}
		if pool == nil {
			return "", nil
		}
		classDesc := pool.utf8At(classInfoIndex)
		extractDescriptorRefs(classDesc, refs)
		return "c:" + classDesc, nil
	case '@':
		return decodeAnnotation(reader, pool, refs)
	case '[':
		valueCount, err := reader.u2()
		if err != nil {
			return "", err
		}
		var values []string
		if pool != nil {
			values = make([]string, 0, valueCount)
		}
		for i := 0; i < int(valueCount); i++ {
			elemValue, err := decodeElementValue(reader, pool, refs)
			if err != nil {
				return "", err
			}
			if pool != nil {
				values = append(values, elemValue)
			}
		}
		if pool == nil {
			return "", nil
		}
		return "[" + strings.Join(values, ",") + "]", nil
	default:
		return "", fmt.Errorf("unknown annotation element_value tag %q", tag)
	}
}

func extractDescriptorRefs(descriptor string, refs map[string]struct{}) {
	for i := 0; i < len(descriptor); i++ {
		if descriptor[i] != 'L' {
			continue
		}
		end := i + 1
		for end < len(descriptor) && descriptor[end] != ';' && descriptor[end] != '<' {
			end++
		}
		if end > i+1 && end < len(descriptor) {
			className := descriptor[i+1 : end]
			if strings.ContainsRune(className, '/') || !strings.ContainsAny(className, "()[") {
				refs[strings.ReplaceAll(className, "/", ".")] = struct{}{}
			}
		}
		i = end
	}
}

func parseClassFile(data []byte) (classInfo, error) {
	return parseClassForDiscovery(data, false)
}

func parseClassForDiscovery(data []byte, filtering bool) (classInfo, error) {
	reader := byteReader{data: data}
	majorVersion, pool, err := readClassHeader(&reader, false)
	if err != nil {
		return classInfo{}, err
	}
	usesReflection := pool.usesReflection()

	classFlags, err := reader.u2()
	if err != nil {
		return classInfo{}, err
	}
	thisClass, err := reader.u2()
	if err != nil {
		return classInfo{}, err
	}
	binaryName := pool.className(thisClass)
	if binaryName == "" {
		return classInfo{}, fmt.Errorf("invalid this_class index %d", thisClass)
	}

	superClass, err := reader.u2()
	if err != nil {
		return classInfo{}, err
	}
	superName := ""
	if superClass != 0 {
		superName = pool.className(superClass)
	}
	interfaceCount, err := reader.u2()
	if err != nil {
		return classInfo{}, err
	}
	if err := reader.skip(int(interfaceCount) * 2); err != nil {
		return classInfo{}, err
	}

	fieldCount, err := reader.u2()
	if err != nil {
		return classInfo{}, err
	}
	var fieldAnnotations []string
	for i := 0; i < int(fieldCount); i++ {
		if err := reader.skip(6); err != nil {
			return classInfo{}, err
		}
		annotations, err := readVisibleAnnotationTypes(&reader, &pool)
		if err != nil {
			return classInfo{}, err
		}
		fieldAnnotations = append(fieldAnnotations, annotations...)
	}

	methodCount, err := reader.u2()
	if err != nil {
		return classInfo{}, err
	}
	isConcreteClass := classFlags&(accInterface|accAbstract|accAnnotation|accModule|accSynthetic) == 0
	isAnnotation := classFlags&accAnnotation != 0
	canRunInstanceMain := classFlags&(accInterface|accAbstract|accAnnotation|accModule) == 0
	bestRank := 0
	hasAccessibleNoArgCtr := false
	var rawTestMethods []parsedTestMethod
	var methodAnnotations []string
	var annotatedMethods []annotatedMethod

	for i := 0; i < int(methodCount); i++ {
		methodFlags, err := reader.u2()
		if err != nil {
			return classInfo{}, err
		}
		methodNameIndex, err := reader.u2()
		if err != nil {
			return classInfo{}, err
		}
		methodDescIndex, err := reader.u2()
		if err != nil {
			return classInfo{}, err
		}
		annotations, err := readVisibleAnnotationTypes(&reader, &pool)
		if err != nil {
			return classInfo{}, err
		}

		if int(methodNameIndex) >= len(pool.utf8) || int(methodDescIndex) >= len(pool.utf8) {
			continue
		}
		methodName := pool.utf8At(methodNameIndex)
		methodDesc := pool.utf8At(methodDescIndex)

		if methodName == "<init>" && methodDesc == "()V" && methodFlags&(accPrivate|accSynthetic) == 0 {
			hasAccessibleNoArgCtr = true
			continue
		}

		if methodFlags&(accPrivate|accAbstract|accSynthetic|accBridge) != 0 {
			continue
		}

		if len(annotations) > 0 {
			methodAnnotations = append(methodAnnotations, annotations...)
			if filtering {
				annotatedMethods = append(annotatedMethods, annotatedMethod{
					name:       methodName,
					descriptor: methodDesc,
					simpleTest: methodDesc == "()V" && slices.Contains(annotations, "Lorg/junit/jupiter/api/Test;"),
				})
			}
		}

		isStatic := methodFlags&accStatic != 0
		isPublic := methodFlags&accPublic != 0

		if methodName == "main" {
			rank := 0
			switch {
			case isPublic && isStatic && methodDesc == "([Ljava/lang/String;)V":
				rank = 4
			case isStatic && methodDesc == "([Ljava/lang/String;)V":
				rank = 3
			case isStatic && methodDesc == "()V":
				rank = 2
			case !isStatic && canRunInstanceMain && (methodDesc == "([Ljava/lang/String;)V" || methodDesc == "()V"):
				rank = 1
			}
			if rank > bestRank {
				bestRank = rank
			}
		}

		if isConcreteClass && strings.HasPrefix(methodName, "test") && methodDesc == "()V" {
			rawTestMethods = append(rawTestMethods, parsedTestMethod{
				Name:     methodName,
				IsStatic: isStatic,
			})
		}
	}

	classAnnotations, err := readVisibleAnnotationTypes(&reader, &pool)
	if err != nil {
		return classInfo{}, err
	}

	var testMethods []parsedTestMethod
	if isConcreteClass && len(rawTestMethods) > 0 {
		for _, testMethod := range rawTestMethods {
			if testMethod.IsStatic || hasAccessibleNoArgCtr {
				testMethods = append(testMethods, testMethod)
			}
		}
	}

	return classInfo{
		BinaryName:        binaryName,
		SuperName:         superName,
		MajorVersion:      majorVersion,
		MainRank:          bestRank,
		UsesReflection:    usesReflection,
		IsConcreteClass:   isConcreteClass,
		IsAnnotation:      isAnnotation,
		TestMethods:       testMethods,
		ClassAnnotations:  classAnnotations,
		FieldAnnotations:  fieldAnnotations,
		MethodAnnotations: methodAnnotations,
		HasInterfaces:     interfaceCount != 0,
		AnnotatedMethods:  annotatedMethods,
	}, nil
}

func readVisibleAnnotationTypes(reader *byteReader, pool *constPool) ([]string, error) {
	var types []string
	err := forEachAttribute(reader, pool, func(attrName string, attrBytes []byte) {
		if attrName != "RuntimeVisibleAnnotations" {
			return
		}
		attrReader := byteReader{data: attrBytes}
		annCount, err := attrReader.u2()
		if err != nil {
			return
		}
		for annIdx := 0; annIdx < int(annCount); annIdx++ {
			typeIndex, err := attrReader.u2()
			if err != nil {
				break
			}
			if typeDesc := pool.utf8At(typeIndex); typeDesc != "" {
				types = append(types, typeDesc)
			}
			if _, err := decodeAnnotationPairs(&attrReader, nil, nil); err != nil {
				break
			}
		}
	})
	if err != nil {
		return nil, err
	}
	return types, nil
}

func sortMainCandidates(candidates []MainCandidate) {
	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].Nested != candidates[j].Nested {
			return !candidates[i].Nested
		}
		if candidates[i].Rank != candidates[j].Rank {
			return candidates[i].Rank > candidates[j].Rank
		}
		return candidates[i].ClassName < candidates[j].ClassName
	})
}

func findMainClasses(classesDir string) ([]MainCandidate, error) {
	var candidates []MainCandidate
	err := filepath.WalkDir(classesDir, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".class") {
			return nil
		}
		candidate, isMain, err := readMainCandidate(path)
		if err != nil {
			return err
		}
		if isMain {
			candidates = append(candidates, candidate)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	sortMainCandidates(candidates)
	return candidates, nil
}

func readMainCandidate(path string) (MainCandidate, bool, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return MainCandidate{}, false, err
	}
	info, err := parseClassFile(data)
	if err != nil {
		return MainCandidate{}, false, fmt.Errorf("parse %s: %w", path, err)
	}
	if info.MainRank == 0 {
		return MainCandidate{}, false, nil
	}
	simpleName := info.BinaryName
	if idx := strings.LastIndexByte(simpleName, '.'); idx >= 0 {
		simpleName = simpleName[idx+1:]
	}
	return MainCandidate{
		ClassName:  info.BinaryName,
		SimpleName: simpleName,
		Rank:       info.MainRank,
		Nested:     strings.Contains(simpleName, "$"),
	}, true, nil
}

func selectMainClass(candidates []MainCandidate, sourceName, explicitMain string) (string, error) {
	if explicitMain != "" {
		if !strings.Contains(explicitMain, ".") {
			var matches []MainCandidate
			for _, candidate := range candidates {
				if candidate.SimpleName == explicitMain {
					matches = append(matches, candidate)
				}
			}
			if len(matches) == 1 {
				return matches[0].ClassName, nil
			}
		}
		return explicitMain, nil
	}
	if len(candidates) == 0 {
		return "", fmt.Errorf("no main method found in %s", sourceName)
	}

	pool := candidates
	var topLevel []MainCandidate
	for _, candidate := range candidates {
		if !candidate.Nested {
			topLevel = append(topLevel, candidate)
		}
	}
	if len(topLevel) > 0 {
		pool = topLevel
	}

	if len(pool) == 1 {
		return pool[0].ClassName, nil
	}

	baseName := strings.TrimSuffix(filepath.Base(sourceName), ".java")
	var baseMatches []MainCandidate
	for _, candidate := range pool {
		if candidate.SimpleName == baseName {
			baseMatches = append(baseMatches, candidate)
		}
	}
	if len(baseMatches) == 1 {
		return baseMatches[0].ClassName, nil
	}

	names := make([]string, len(pool))
	for i, candidate := range pool {
		names[i] = candidate.ClassName
	}
	return "", fmt.Errorf("multiple main classes found in %s (%s); pass --main <ClassName>", sourceName, strings.Join(names, ", "))
}

func jarUsesReflection(jarPath string) (bool, error) {
	zipReader, err := zip.OpenReader(jarPath)
	if err != nil {
		return false, err
	}
	defer zipReader.Close()

	for _, zipFile := range zipReader.File {
		if zipFile.FileInfo().IsDir() || !strings.HasSuffix(zipFile.Name, ".class") || strings.HasSuffix(zipFile.Name, "module-info.class") {
			continue
		}
		entryReader, err := zipFile.Open()
		if err != nil {
			return false, err
		}
		data, err := io.ReadAll(entryReader)
		_ = entryReader.Close()
		if err != nil {
			return false, err
		}
		reader := byteReader{data: data}
		if _, pool, err := readClassHeader(&reader, false); err == nil && pool.usesReflection() {
			return true, nil
		}
	}
	return false, nil
}

func classesDirUsesReflection(classesDir string) (bool, error) {
	found := false
	errStop := errors.New("reflection found")
	err := filepath.WalkDir(classesDir, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".class") || entry.Name() == "module-info.class" {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		reader := byteReader{data: data}
		if _, pool, err := readClassHeader(&reader, false); err == nil && pool.usesReflection() {
			found = true
			return errStop
		}
		return nil
	})
	if errors.Is(err, errStop) {
		return true, nil
	}
	return found, err
}

type junitTests struct {
	classes     []string
	selectors   []string
	annotations []string
}

func discoverTests(classesDir, filter string) (plainTests []TestMethod, junit junitTests, err error) {
	parsedByName := make(map[string]classInfo)
	displayMatches := make(map[string]bool)

	err = filepath.WalkDir(classesDir, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".class") || entry.Name() == "module-info.class" {
			return nil
		}
		data, readErr := os.ReadFile(path)
		if readErr != nil {
			return readErr
		}
		info, parseErr := parseClassForDiscovery(data, filter != "")
		if parseErr != nil {
			return fmt.Errorf("parse %s: %w", path, parseErr)
		}
		parsedByName[info.BinaryName] = info
		if filter != "" && slices.Contains(info.MethodAnnotations, junitDisplayName) && bytes.Contains(data, []byte(filter)) {
			displayMatches[info.BinaryName] = true
		}
		return nil
	})
	if err != nil {
		return nil, junit, err
	}

	junitMethodAnnotations := map[string]bool{
		"Lorg/junit/jupiter/api/Test;":                     true,
		"Lorg/junit/jupiter/params/ParameterizedTest;":     true,
		"Lorg/junit/jupiter/api/RepeatedTest;":             true,
		"Lorg/junit/jupiter/api/TestFactory;":              true,
		"Lorg/junit/jupiter/api/TestTemplate;":             true,
		"Lorg/junit/platform/commons/annotation/Testable;": true,
		"Lcom/tngtech/archunit/junit/ArchTest;":            true,
	}
	junitFieldAnnotations := map[string]bool{
		"Lcom/tngtech/archunit/junit/ArchTest;": true,
	}
	junitClassAnnotations := map[string]bool{
		"Lorg/junit/jupiter/api/Nested;":                   true,
		"Lorg/junit/platform/suite/api/Suite;":             true,
		"Lorg/junit/platform/commons/annotation/Testable;": true,
		"Lcom/tngtech/archunit/junit/AnalyzeClasses;":      true,
	}

	// Propagate custom meta-annotations declared inside src/test (e.g. @FastTest annotated with @Test).
	for {
		progressed := false
		for _, info := range parsedByName {
			if !info.IsAnnotation {
				continue
			}
			descriptor := "L" + strings.ReplaceAll(info.BinaryName, ".", "/") + ";"
			if junitMethodAnnotations[descriptor] && junitClassAnnotations[descriptor] {
				continue
			}
			for _, ann := range info.ClassAnnotations {
				if junitMethodAnnotations[ann] && !junitMethodAnnotations[descriptor] {
					junitMethodAnnotations[descriptor] = true
					progressed = true
				}
				if junitClassAnnotations[ann] && !junitClassAnnotations[descriptor] {
					junitClassAnnotations[descriptor] = true
					progressed = true
				}
			}
		}
		if !progressed {
			break
		}
	}

	hasAny := func(items []string, set map[string]bool) bool {
		for _, item := range items {
			if set[item] {
				return true
			}
		}
		return false
	}

	hasDirectJUnit := make(map[string]bool)
	for name, info := range parsedByName {
		if info.IsAnnotation {
			continue
		}
		if hasAny(info.MethodAnnotations, junitMethodAnnotations) ||
			hasAny(info.FieldAnnotations, junitFieldAnnotations) ||
			hasAny(info.ClassAnnotations, junitClassAnnotations) {
			hasDirectJUnit[name] = true
		}
	}

	// Map nested classes with JUnit tests up to their enclosing class before propagating inheritance,
	// so ConcreteOuter extends AbstractOuterWithNested still discovers the tests.
	hasJUnit := make(map[string]bool, len(hasDirectJUnit))
	for name := range hasDirectJUnit {
		hasJUnit[name] = true
		if dollarIdx := strings.IndexByte(name, '$'); dollarIdx >= 0 {
			hasJUnit[name[:dollarIdx]] = true
		}
	}
	for {
		progressed := false
		for name, info := range parsedByName {
			if hasJUnit[name] || info.SuperName == "" {
				continue
			}
			if hasJUnit[info.SuperName] {
				hasJUnit[name] = true
				progressed = true
			}
		}
		if !progressed {
			break
		}
	}

	// Select top-level concrete classes for JUnit Platform LauncherFactory.
	junitClassSet := make(map[string]bool)
	for name := range hasJUnit {
		topLevelName := name
		if dollarIdx := strings.IndexByte(topLevelName, '$'); dollarIdx >= 0 {
			topLevelName = topLevelName[:dollarIdx]
		}
		if topInfo, exists := parsedByName[topLevelName]; exists && topInfo.IsConcreteClass {
			junitClassSet[topLevelName] = true
		}
	}

	junit.classes = slices.Sorted(maps.Keys(junitClassSet))
	if filter != "" {
		junit.narrow(filter, parsedByName, displayMatches)
	}

	for _, info := range parsedByName {
		if !info.IsConcreteClass || len(info.TestMethods) == 0 || junitClassSet[info.BinaryName] {
			continue
		}
		packageName := ""
		simpleName := info.BinaryName
		if idx := strings.LastIndexByte(info.BinaryName, '.'); idx >= 0 {
			packageName = info.BinaryName[:idx]
			simpleName = info.BinaryName[idx+1:]
		}
		if strings.Contains(simpleName, "$") {
			continue
		}
		for _, method := range info.TestMethods {
			plainTests = append(plainTests, TestMethod{
				ClassName:   info.BinaryName,
				SimpleName:  simpleName,
				PackageName: packageName,
				MethodName:  method.Name,
				IsStatic:    method.IsStatic,
			})
		}
	}

	sort.SliceStable(plainTests, func(i, j int) bool {
		return plainTests[i].ClassName < plainTests[j].ClassName
	})
	return plainTests, junit, nil
}

func classpathHasClass(entries []string, classRelPath string) bool {
	for _, entry := range entries {
		if entry == "" {
			continue
		}
		info, err := os.Stat(entry)
		if err != nil {
			continue
		}
		if info.IsDir() {
			if _, statErr := os.Stat(filepath.Join(entry, filepath.FromSlash(classRelPath))); statErr == nil {
				return true
			}
			continue
		}
		if strings.HasSuffix(entry, ".jar") {
			zipReader, err := zip.OpenReader(entry)
			if err != nil {
				continue
			}
			found := false
			for _, zipFile := range zipReader.File {
				if zipFile.Name == classRelPath {
					found = true
					break
				}
			}
			_ = zipReader.Close()
			if found {
				return true
			}
		}
	}
	return false
}
