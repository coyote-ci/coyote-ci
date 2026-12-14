package repository

import "errors"

var ErrDirectoryMappingRevision = errors.New("directory mapping does not exist at the expected revision")
var ErrDirectoryMappingConflict = errors.New("directory mapping already exists")
var ErrDirectoryMappingNotFound = errors.New("directory mapping not found")
