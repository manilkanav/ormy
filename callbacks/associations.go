package callbacks

import (
	"fmt"
	"reflect"
	"strings"

	"github.com/ormy-go/ormy"
	"github.com/ormy-go/ormy/clause"
	"github.com/ormy-go/ormy/schema"
	"github.com/ormy-go/ormy/utils"
)

// mapUpdateNames is the keys of an update's map values, nil for any other statement. Such an update saves only the
// associations the map names (or Select names), not every one loaded in its model: Model(&user).Update("age", 1)
// would otherwise write back user's loaded pets, and insert again one deleted since it was loaded (gorm#7599).
func mapUpdateNames(db *ormy.DB, create bool) map[string]interface{} {
	if create {
		return nil
	}
	switch dest := db.Statement.Dest.(type) {
	case map[string]interface{}:
		return dest
	case *map[string]interface{}:
		if dest != nil {
			return *dest
		}
	}
	return nil
}

func skipAssociation(rel *schema.Relationship, selectColumns map[string]bool, restricted bool, mapNames map[string]interface{}) bool {
	v, ok := selectColumns[rel.Name]
	if (ok && !v) || (!ok && restricted) {
		return true
	}
	if _, named := mapNames[rel.Name]; mapNames != nil && !named && !ok {
		return true
	}
	return false
}

func SaveBeforeAssociations(create bool) func(db *ormy.DB) {
	return func(db *ormy.DB) {
		if db.Error != nil || db.Statement.Schema == nil {
			return
		}

		selectColumns, restricted := db.Statement.SelectAndOmitColumns(create, !create)
		mapNames := mapUpdateNames(db, create)

		for _, rel := range db.Statement.Schema.Relationships.BelongsTo {
			if !skipAssociation(rel, selectColumns, restricted, mapNames) {
				saveBelongsTo(db, rel, selectColumns, restricted)
			}
		}
	}
}

func saveBelongsTo(db *ormy.DB, rel *schema.Relationship, selectColumns map[string]bool, restricted bool) {
	switch db.Statement.ReflectValue.Kind() {
	case reflect.Slice, reflect.Array:
		objs, elems, distinctElems := belongsToElems(db, rel)
		if len(objs) > 0 && saveAssociations(db, rel, distinctElems, selectColumns, restricted, nil) == nil {
			for i, obj := range objs {
				setBelongsToReferences(db, rel, obj, elems.Index(i))
			}
		}
	case reflect.Struct:
		if _, zero := rel.Field.ValueOf(db.Statement.Context, db.Statement.ReflectValue); !zero {
			rv := pointerTo(rel.Field.ReflectValueOf(db.Statement.Context, db.Statement.ReflectValue))
			if saveAssociations(db, rel, rv, selectColumns, restricted, nil) == nil {
				setBelongsToReferences(db, rel, db.Statement.ReflectValue, rv)
			}
		}
	}
}

// belongsToElems returns the statement's records that have the relation, the related record of each, and the related
// records without duplicates.
func belongsToElems(db *ormy.DB, rel *schema.Relationship) (objs []reflect.Value, elems, distinctElems reflect.Value) {
	elems = newPointerSlice(rel.Field.FieldType)
	distinctElems = newPointerSlice(rel.Field.FieldType)
	seen := seenRecords{}

	for i := 0; i < db.Statement.ReflectValue.Len(); i++ {
		obj := db.Statement.ReflectValue.Index(i)
		if reflect.Indirect(obj).Kind() != reflect.Struct {
			break
		}
		if _, zero := rel.Field.ValueOf(db.Statement.Context, obj); !zero {
			rv := pointerTo(rel.Field.ReflectValueOf(db.Statement.Context, obj))
			objs = append(objs, obj)
			elems = reflect.Append(elems, rv)
			if seen.add(db, rel, rv) {
				distinctElems = reflect.Append(distinctElems, rv)
			}
		}
	}
	return objs, elems, distinctElems
}

// setBelongsToReferences copies the key of the saved elem to the foreign key of obj.
func setBelongsToReferences(db *ormy.DB, rel *schema.Relationship, obj, elem reflect.Value) {
	for _, ref := range rel.References {
		if ref.OwnPrimaryKey {
			continue
		}
		pv, _ := ref.PrimaryKey.ValueOf(db.Statement.Context, elem)
		db.AddError(ref.ForeignKey.Set(db.Statement.Context, obj, pv))

		if dest, ok := db.Statement.Dest.(map[string]interface{}); ok {
			dest[ref.ForeignKey.DBName] = pv
			if _, ok := dest[rel.Name]; ok {
				dest[rel.Name] = elem.Interface()
			}
		}
	}
}

// newPointerSlice returns an empty slice for pointers to records, given the type of a record or of its pointer.
func newPointerSlice(typ reflect.Type) reflect.Value {
	if typ.Kind() != reflect.Pointer {
		typ = reflect.PointerTo(typ)
	}
	return reflect.MakeSlice(reflect.SliceOf(typ), 0, 10)
}

func pointerTo(v reflect.Value) reflect.Value {
	if v.Kind() != reflect.Pointer {
		return v.Addr()
	}
	return v
}

// seenRecords holds the primary keys of the related records collected so far.
type seenRecords map[string]bool

// add reports whether elem is new. A record without a complete primary key always is.
func (seen seenRecords) add(db *ormy.DB, rel *schema.Relationship, elem reflect.Value) bool {
	primaryValues := make([]interface{}, 0, len(rel.FieldSchema.PrimaryFields))
	for _, pf := range rel.FieldSchema.PrimaryFields {
		if pfv, zero := pf.ValueOf(db.Statement.Context, elem); !zero {
			primaryValues = append(primaryValues, pfv)
		}
	}

	cacheKey := utils.ToStringKey(primaryValues...)
	if len(primaryValues) == len(rel.FieldSchema.PrimaryFields) && seen[cacheKey] {
		return false
	}
	if cacheKey != "" { // has primary fields
		seen[cacheKey] = true
	}
	return true
}

func SaveAfterAssociations(create bool) func(db *ormy.DB) {
	return func(db *ormy.DB) {
		if db.Error != nil || db.Statement.Schema == nil {
			return
		}

		selectColumns, restricted := db.Statement.SelectAndOmitColumns(create, !create)
		mapNames := mapUpdateNames(db, create)
		saveEach := func(rels []*schema.Relationship, save func(*ormy.DB, *schema.Relationship, map[string]bool, bool)) {
			for _, rel := range rels {
				if !skipAssociation(rel, selectColumns, restricted, mapNames) {
					save(db, rel, selectColumns, restricted)
				}
			}
		}

		saveEach(db.Statement.Schema.Relationships.HasOne, saveHasOne)
		saveEach(db.Statement.Schema.Relationships.HasMany, saveHasMany)
		saveEach(db.Statement.Schema.Relationships.Many2Many, saveMany2Many)
	}
}

func saveHasOne(db *ormy.DB, rel *schema.Relationship, selectColumns map[string]bool, restricted bool) {
	// relatedRecord returns the related record of obj with its foreign key set.
	relatedRecord := func(obj reflect.Value) (elem reflect.Value, ok bool) {
		if _, zero := rel.Field.ValueOf(db.Statement.Context, obj); zero {
			return elem, false
		}
		elem = pointerTo(rel.Field.ReflectValueOf(db.Statement.Context, obj))
		setForeignKeys(db, rel, obj, elem)
		return elem, true
	}

	switch db.Statement.ReflectValue.Kind() {
	case reflect.Slice, reflect.Array:
		elems := newPointerSlice(rel.Field.FieldType)
		eachRecord(db.Statement.ReflectValue, func(obj reflect.Value) {
			if elem, ok := relatedRecord(obj); ok {
				elems = reflect.Append(elems, elem)
			}
		})
		if elems.Len() > 0 {
			_ = saveAssociations(db, rel, elems, selectColumns, restricted, foreignKeyColumns(rel))
		}
	case reflect.Struct:
		if elem, ok := relatedRecord(db.Statement.ReflectValue); ok {
			_ = saveAssociations(db, rel, elem, selectColumns, restricted, foreignKeyColumns(rel))
		}
	}
}

func saveHasMany(db *ormy.DB, rel *schema.Relationship, selectColumns map[string]bool, restricted bool) {
	elems := newPointerSlice(rel.Field.IndirectFieldType.Elem())
	seen := seenRecords{}

	eachRecord(db.Statement.ReflectValue, func(obj reflect.Value) {
		eachRelated(db, rel, obj, func(elem reflect.Value) {
			setForeignKeys(db, rel, obj, elem)
			if seen.add(db, rel, elem) {
				elems = reflect.Append(elems, pointerTo(elem))
			}
		})
	})

	if elems.Len() > 0 && db.Error == nil {
		_ = saveAssociations(db, rel, elems, selectColumns, restricted, foreignKeyColumns(rel))
	}
}

func saveMany2Many(db *ormy.DB, rel *schema.Relationship, selectColumns map[string]bool, restricted bool) {
	var objs, elems []reflect.Value
	distinctElems := newPointerSlice(rel.Field.IndirectFieldType.Elem())
	seen := seenRecords{}

	eachRecord(db.Statement.ReflectValue, func(obj reflect.Value) {
		eachRelated(db, rel, obj, func(elem reflect.Value) {
			elem = pointerTo(elem)
			objs = append(objs, obj)
			elems = append(elems, elem)
			if seen.add(db, rel, elem) {
				distinctElems = reflect.Append(distinctElems, elem)
			}
		})
	})
	if len(elems) == 0 || db.Error != nil {
		return
	}

	if v, ok := selectColumns[rel.Name+".*"]; !ok || v {
		_ = saveAssociations(db, rel, distinctElems, selectColumns, restricted, nil)
	}

	// The join rows need the keys that saving the related records filled in.
	joins := newPointerSlice(rel.JoinTable.ModelType)
	for i, elem := range elems {
		joins = reflect.Append(joins, newJoinRecord(db, rel, objs[i], elem))
	}

	db.AddError(db.Session(&ormy.Session{NewDB: true}).Clauses(clause.OnConflict{DoNothing: true}).Session(&ormy.Session{
		SkipHooks:                db.Statement.SkipHooks,
		DisableNestedTransaction: true,
	}).Create(joins.Interface()).Error)
}

// newJoinRecord returns the join table's record that links obj to elem.
func newJoinRecord(db *ormy.DB, rel *schema.Relationship, obj, elem reflect.Value) reflect.Value {
	joinValue := reflect.New(rel.JoinTable.ModelType)
	for _, ref := range rel.References {
		var value interface{} = ref.PrimaryValue
		if ref.OwnPrimaryKey {
			value, _ = ref.PrimaryKey.ValueOf(db.Statement.Context, obj)
		} else if ref.PrimaryValue == "" {
			value, _ = ref.PrimaryKey.ValueOf(db.Statement.Context, elem)
		}
		db.AddError(ref.ForeignKey.Set(db.Statement.Context, joinValue, value))
	}
	return joinValue
}

// setForeignKeys sets the foreign keys of record that refer to owner: its primary key and a polymorphic type.
func setForeignKeys(db *ormy.DB, rel *schema.Relationship, owner, record reflect.Value) {
	for _, ref := range rel.References {
		if ref.OwnPrimaryKey {
			fv, _ := ref.PrimaryKey.ValueOf(db.Statement.Context, owner)
			db.AddError(ref.ForeignKey.Set(db.Statement.Context, record, fv))
		} else if ref.PrimaryValue != "" {
			db.AddError(ref.ForeignKey.Set(db.Statement.Context, record, ref.PrimaryValue))
		}
	}
}

func foreignKeyColumns(rel *schema.Relationship) []string {
	columns := make([]string, 0, len(rel.References))
	for _, ref := range rel.References {
		columns = append(columns, ref.ForeignKey.DBName)
	}
	return columns
}

// eachRecord calls fc with value if it is a struct, or with each struct in it if it is a slice.
func eachRecord(value reflect.Value, fc func(obj reflect.Value)) {
	switch value.Kind() {
	case reflect.Slice, reflect.Array:
		for i := 0; i < value.Len(); i++ {
			if obj := value.Index(i); reflect.Indirect(obj).Kind() == reflect.Struct {
				fc(obj)
			}
		}
	case reflect.Struct:
		fc(value)
	}
}

// eachRelated calls fc with each related record of obj, for a relation that holds a slice.
func eachRelated(db *ormy.DB, rel *schema.Relationship, obj reflect.Value, fc func(elem reflect.Value)) {
	if _, zero := rel.Field.ValueOf(db.Statement.Context, obj); zero {
		return
	}
	related := reflect.Indirect(rel.Field.ReflectValueOf(db.Statement.Context, obj))
	for i := 0; i < related.Len(); i++ {
		elem := related.Index(i)

		if !reflect.Indirect(elem).IsValid() {
			db.AddError(fmt.Errorf("association %s #%d is invalid: %w", rel.Name, i, ormy.ErrInvalidData))
			return
		}

		fc(elem)
	}
}

func onConflictOption(stmt *ormy.Statement, s *schema.Schema, defaultUpdatingColumns []string) (onConflict clause.OnConflict) {
	if len(defaultUpdatingColumns) > 0 || stmt.DB.FullSaveAssociations {
		onConflict.Columns = make([]clause.Column, 0, len(s.PrimaryFieldDBNames))
		for _, dbName := range s.PrimaryFieldDBNames {
			onConflict.Columns = append(onConflict.Columns, clause.Column{Name: dbName})
		}

		onConflict.UpdateAll = stmt.DB.FullSaveAssociations
		if !onConflict.UpdateAll {
			onConflict.DoUpdates = clause.AssignmentColumns(defaultUpdatingColumns)
		}
	} else {
		onConflict.DoNothing = true
	}

	return
}

func saveAssociations(db *ormy.DB, rel *schema.Relationship, rValues reflect.Value, selectColumns map[string]bool, restricted bool, defaultUpdatingColumns []string) error {
	// stop save association loop
	if checkAssociationsSaved(db, rValues) {
		return nil
	}

	selects, omits := relationColumns(selectColumns, rel.Name+".")
	onConflict := onConflictOption(db.Statement, rel.FieldSchema, defaultUpdatingColumns)

	tx := db.Session(&ormy.Session{NewDB: true}).Clauses(onConflict).Session(&ormy.Session{
		FullSaveAssociations:     db.FullSaveAssociations,
		SkipHooks:                db.Statement.SkipHooks,
		DisableNestedTransaction: true,
	})

	db.Statement.Settings.Range(func(k, v interface{}) bool {
		tx.Statement.Settings.Store(k, v)
		return true
	})

	if tx.Statement.FullSaveAssociations {
		tx = tx.Set("gorm:update_track_time", true)
	}

	if len(selects) > 0 {
		tx = tx.Select(selects)
	} else if restricted && len(omits) == 0 {
		tx = tx.Omit(clause.Associations)
	}

	if len(omits) > 0 {
		tx = tx.Omit(omits...)
	}

	return db.AddError(tx.Create(rValues.Interface()).Error)
}

// relationColumns returns the selected and omitted columns of one relation, given its "Name." prefix.
func relationColumns(selectColumns map[string]bool, refName string) (selects, omits []string) {
	for name, ok := range selectColumns {
		columnName, found := strings.CutPrefix(name, refName)
		if !found || columnName == "" {
			continue
		}
		if ok {
			selects = append(selects, columnName)
		} else {
			omits = append(omits, columnName)
		}
	}
	return selects, omits
}

// check association values has been saved
// if values kind is Struct, check it has been saved
// if values kind is Slice/Array, check all items have been saved
var visitMapStoreKey = "gorm:saved_association_map"

func checkAssociationsSaved(db *ormy.DB, values reflect.Value) bool {
	if visit, ok := db.Get(visitMapStoreKey); ok {
		if v, ok := visit.(*visitMap); ok {
			if loadOrStoreVisitMap(v, values) {
				return true
			}
		}
	} else {
		vistMap := make(visitMap)
		loadOrStoreVisitMap(&vistMap, values)
		db.Set(visitMapStoreKey, &vistMap)
	}

	return false
}
