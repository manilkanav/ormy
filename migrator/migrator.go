// Package migrator provides the interface and implementation for database schema migration in GORM.
package migrator

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/ormy-go/ormy"
	"github.com/ormy-go/ormy/clause"
	"github.com/ormy-go/ormy/logger"
	"github.com/ormy-go/ormy/schema"
)

// This regular expression seeks to find a sequence of digits (\d+) among zero or more non-digit characters (\D*),
// with a possible trailing non-digit character (\D?).

// For example, values that can pass this regular expression are:
// - "123"
// - "abc456"
// -"%$#@789"
var regFullDataType = regexp.MustCompile(`\D*(\d+)\D?`)

// TODO:? Create const vars for raw sql queries ?

var _ ormy.Migrator = (*Migrator)(nil)

// Migrator m struct
type Migrator struct {
	Config
}

// Config schema config
type Config struct {
	CreateIndexAfterCreateTable bool
	DB                          *ormy.DB
	ormy.Dialector
}

type printSQLLogger struct {
	logger.Interface
}

func (l *printSQLLogger) Trace(ctx context.Context, begin time.Time, fc func() (sql string, rowsAffected int64), err error) {
	sql, _ := fc()
	fmt.Println(sql + ";")
	l.Interface.Trace(ctx, begin, fc, err)
}

// GormDataTypeInterface gorm data type interface
type GormDataTypeInterface interface {
	GormDBDataType(*ormy.DB, *schema.Field) string
}

// RunWithValue run migration with statement value
func (m Migrator) RunWithValue(value interface{}, fc func(*ormy.Statement) error) error {
	stmt := &ormy.Statement{DB: m.DB}
	if m.DB.Statement != nil {
		stmt.Table = m.DB.Statement.Table
		stmt.TableExpr = m.DB.Statement.TableExpr
	}

	if table, ok := value.(string); ok {
		stmt.Table = table
	} else if err := stmt.ParseWithSpecialTableName(value, stmt.Table); err != nil {
		return err
	}

	return fc(stmt)
}

// DataTypeOf return field's db data type
func (m Migrator) DataTypeOf(field *schema.Field) string {
	fieldValue := reflect.New(field.IndirectFieldType)
	if dataTyper, ok := fieldValue.Interface().(GormDataTypeInterface); ok {
		if dataType := dataTyper.GormDBDataType(m.DB, field); dataType != "" {
			return dataType
		}
	}

	return m.Dialector.DataTypeOf(field)
}

// FullDataTypeOf returns field's db full data type
func (m Migrator) FullDataTypeOf(field *schema.Field) (expr clause.Expr) {
	expr.SQL = m.DataTypeOf(field)

	if field.NotNull {
		expr.SQL += " NOT NULL"
	}

	if field.HasDefaultValue && (field.DefaultValueInterface != nil || field.DefaultValue != "") {
		if field.DefaultValueInterface != nil {
			defaultStmt := &ormy.Statement{Vars: []interface{}{field.DefaultValueInterface}}
			m.Dialector.BindVarTo(defaultStmt, defaultStmt, field.DefaultValueInterface)
			expr.SQL += " DEFAULT " + m.Dialector.Explain(defaultStmt.SQL.String(), field.DefaultValueInterface)
		} else if field.DefaultValue != "(-)" {
			expr.SQL += " DEFAULT " + field.DefaultValue
		}
	}

	return
}

func (m Migrator) GetQueryAndExecTx() (queryTx, execTx *ormy.DB) {
	queryTx = m.DB.Session(&ormy.Session{})
	execTx = queryTx
	if m.DB.DryRun {
		queryTx.DryRun = false
		execTx = m.DB.Session(&ormy.Session{Logger: &printSQLLogger{Interface: m.DB.Logger}})
	}
	return queryTx, execTx
}

// AutoMigrate auto migrate values
func (m Migrator) AutoMigrate(values ...interface{}) error {
	for _, value := range m.ReorderModels(values, true) {
		queryTx, execTx := m.GetQueryAndExecTx()
		if !queryTx.Migrator().HasTable(value) {
			if err := execTx.Migrator().CreateTable(value); err != nil {
				return err
			}
		} else if err := m.migrateTable(value, queryTx, execTx); err != nil {
			return err
		}
	}

	return nil
}

// migrateTable adds what the existing table of value lacks.
func (m Migrator) migrateTable(value interface{}, queryTx, execTx *ormy.DB) error {
	return m.RunWithValue(value, func(stmt *ormy.Statement) error {
		if stmt.Schema == nil {
			return errors.New("failed to get schema")
		}

		columnTypes, err := queryTx.Migrator().ColumnTypes(value)
		if err != nil {
			return err
		}

		// ParseIndexes also marks the fields that have a unique index, so it runs before the columns are migrated.
		parseIndexes := stmt.Schema.ParseIndexes()
		var constraints []string
		for _, constraint := range m.parseConstraints(stmt.Schema) {
			constraints = append(constraints, constraint.Name)
		}
		for _, chk := range stmt.Schema.ParseCheckConstraints() {
			constraints = append(constraints, chk.Name)
		}

		if err := migrateColumns(value, stmt.Schema, columnTypes, execTx); err != nil {
			return err
		}

		return createMissing(value, constraints, parseIndexes, queryTx, execTx)
	})
}

// createMissing creates the constraints and indexes that the table of value doesn't have.
func createMissing(value interface{}, constraints []string, indexes []*schema.Index, queryTx, execTx *ormy.DB) error {
	for _, name := range constraints {
		if !queryTx.Migrator().HasConstraint(value, name) {
			if err := execTx.Migrator().CreateConstraint(value, name); err != nil {
				return err
			}
		}
	}

	for _, idx := range indexes {
		if !queryTx.Migrator().HasIndex(value, idx.Name) {
			if err := execTx.Migrator().CreateIndex(value, idx.Name); err != nil {
				return err
			}
		}
	}

	return nil
}

// migrateColumns adds the missing columns and migrates the ones that changed.
func migrateColumns(value interface{}, s *schema.Schema, columnTypes []ormy.ColumnType, execTx *ormy.DB) error {
	for _, dbName := range s.DBNames {
		var foundColumn ormy.ColumnType

		for _, columnType := range columnTypes {
			if columnType.Name() == dbName {
				foundColumn = columnType
				break
			}
		}

		var err error
		if foundColumn == nil {
			// not found, add column
			err = execTx.Migrator().AddColumn(value, dbName)
		} else {
			// found, smartly migrate
			err = execTx.Migrator().MigrateColumn(value, s.FieldsByDBName[dbName], foundColumn)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// parseConstraints returns the foreign key constraints that belong to the table of s, none if they are disabled.
func (m Migrator) parseConstraints(s *schema.Schema) (constraints []*schema.Constraint) {
	if m.DB.DisableForeignKeyConstraintWhenMigrating || m.DB.IgnoreRelationshipsWhenMigrating {
		return nil
	}
	for _, rel := range s.Relationships.Relations {
		if rel.Field.IgnoreMigration {
			continue
		}
		if constraint := rel.ParseConstraint(); constraint != nil && constraint.Schema == s {
			constraints = append(constraints, constraint)
		}
	}
	return constraints
}

// GetTables returns tables
func (m Migrator) GetTables() (tableList []string, err error) {
	err = m.DB.Raw("SELECT TABLE_NAME FROM information_schema.tables where TABLE_SCHEMA=?", m.CurrentDatabase()).
		Scan(&tableList).Error
	return
}

// CreateTable create table in database for values
func (m Migrator) CreateTable(values ...interface{}) error {
	for _, value := range m.ReorderModels(values, false) {
		if err := m.createTable(value); err != nil {
			return err
		}
	}
	return nil
}

func (m Migrator) createTable(value interface{}) error {
	tx := m.DB.Session(&ormy.Session{})
	return m.RunWithValue(value, func(stmt *ormy.Statement) error {
		if stmt.Schema == nil {
			return errors.New("failed to get schema")
		}

		table := tableDefinition{values: []interface{}{m.CurrentTable(stmt)}}
		m.defineColumns(&table, stmt.Schema)

		indexes := stmt.Schema.ParseIndexes()
		if !m.CreateIndexAfterCreateTable {
			defineIndexes(&table, indexes, stmt, tx)
		}

		m.defineConstraints(&table, stmt)

		createTableSQL := "CREATE TABLE ? (" + strings.TrimSuffix(table.sql, ",") + ")"
		if tableOption, ok := m.DB.Get("gorm:table_options"); ok {
			createTableSQL += fmt.Sprint(tableOption)
		}

		if err := tx.Exec(createTableSQL, table.values...).Error; err != nil {
			return err
		}

		if m.CreateIndexAfterCreateTable {
			for i := len(indexes) - 1; i >= 0; i-- { // last one first, the order gorm creates them in
				if err := tx.Migrator().CreateIndex(value, indexes[i].Name); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

// tableDefinition collects what goes between the parentheses of a CREATE TABLE, and the statement's values.
type tableDefinition struct {
	sql    string
	values []interface{}
}

func (t *tableDefinition) add(sql string, values ...interface{}) {
	t.sql += sql + ","
	t.values = append(t.values, values...)
}

// defineColumns adds the columns, and the primary key unless a column's data type has it.
func (m Migrator) defineColumns(table *tableDefinition, s *schema.Schema) {
	hasPrimaryKeyInDataType := false
	for _, dbName := range s.DBNames {
		field := s.FieldsByDBName[dbName]
		if !field.IgnoreMigration {
			hasPrimaryKeyInDataType = hasPrimaryKeyInDataType || strings.Contains(strings.ToUpper(m.DataTypeOf(field)), "PRIMARY KEY")
			table.add("? ?", clause.Column{Name: dbName}, m.DB.Migrator().FullDataTypeOf(field))
		}
	}

	if !hasPrimaryKeyInDataType && len(s.PrimaryFields) > 0 {
		primaryKeys := make([]interface{}, 0, len(s.PrimaryFields))
		for _, field := range s.PrimaryFields {
			primaryKeys = append(primaryKeys, clause.Column{Name: field.DBName})
		}
		var columns interface{} = primaryKeys // one value: the list of columns
		table.add("PRIMARY KEY ?", columns)
	}
}

func defineIndexes(table *tableDefinition, indexes []*schema.Index, stmt *ormy.Statement, tx *ormy.DB) {
	for _, idx := range indexes {
		sql := "INDEX ? ?"
		if idx.Class != "" {
			sql = idx.Class + " " + sql
		}
		if idx.Comment != "" {
			sql += fmt.Sprintf(" COMMENT '%s'", idx.Comment)
		}
		if idx.Option != "" {
			sql += " " + idx.Option
		}
		table.add(sql, clause.Column{Name: idx.Name}, tx.Migrator().(BuildIndexOptionsInterface).BuildIndexOptions(idx.Fields, stmt))
	}
}

// defineConstraints adds the foreign key, unique and check constraints.
func (m Migrator) defineConstraints(table *tableDefinition, stmt *ormy.Statement) {
	for _, constraint := range m.parseConstraints(stmt.Schema) {
		sql, vars := constraint.Build()
		table.add(sql, vars...)
	}

	for _, uni := range stmt.Schema.ParseUniqueConstraints() {
		table.add("CONSTRAINT ? UNIQUE (?)", clause.Column{Name: uni.Name}, clause.Expr{SQL: stmt.Quote(uni.Field.DBName)})
	}

	for _, chk := range stmt.Schema.ParseCheckConstraints() {
		table.add("CONSTRAINT ? CHECK (?)", clause.Column{Name: chk.Name}, clause.Expr{SQL: chk.Constraint})
	}
}

// DropTable drop table for values
func (m Migrator) DropTable(values ...interface{}) error {
	values = m.ReorderModels(values, false)
	for i := len(values) - 1; i >= 0; i-- {
		tx := m.DB.Session(&ormy.Session{})
		if err := m.RunWithValue(values[i], func(stmt *ormy.Statement) error {
			return tx.Exec("DROP TABLE IF EXISTS ?", m.CurrentTable(stmt)).Error
		}); err != nil {
			return err
		}
	}
	return nil
}

// HasTable returns table exists or not for value, value could be a struct or string
func (m Migrator) HasTable(value interface{}) bool {
	var count int64

	// A failed lookup counts as not found.
	_ = m.RunWithValue(value, func(stmt *ormy.Statement) error {
		currentDatabase := m.DB.Migrator().CurrentDatabase()
		return m.DB.Raw("SELECT count(*) FROM information_schema.tables WHERE table_schema = ? AND table_name = ? AND table_type = ?", currentDatabase, stmt.Table, "BASE TABLE").Row().Scan(&count)
	})

	return count > 0
}

// RenameTable rename table from oldName to newName
func (m Migrator) RenameTable(oldName, newName interface{}) error {
	var oldTable, newTable interface{}
	if v, ok := oldName.(string); ok {
		oldTable = clause.Table{Name: v}
	} else {
		stmt := &ormy.Statement{DB: m.DB}
		if err := stmt.Parse(oldName); err == nil {
			oldTable = m.CurrentTable(stmt)
		} else {
			return err
		}
	}

	if v, ok := newName.(string); ok {
		newTable = clause.Table{Name: v}
	} else {
		stmt := &ormy.Statement{DB: m.DB}
		if err := stmt.Parse(newName); err == nil {
			newTable = m.CurrentTable(stmt)
		} else {
			return err
		}
	}

	return m.DB.Exec("ALTER TABLE ? RENAME TO ?", oldTable, newTable).Error
}

// AddColumn create `name` column for value
func (m Migrator) AddColumn(value interface{}, name string) error {
	return m.RunWithValue(value, func(stmt *ormy.Statement) error {
		// avoid using the same name field
		if stmt.Schema == nil {
			return errors.New("failed to get schema")
		}
		f := stmt.Schema.LookUpField(name)
		if f == nil {
			return fmt.Errorf("failed to look up field with name: %s", name)
		}

		if !f.IgnoreMigration {
			return m.DB.Exec(
				"ALTER TABLE ? ADD ? ?",
				m.CurrentTable(stmt), clause.Column{Name: f.DBName}, m.DB.Migrator().FullDataTypeOf(f),
			).Error
		}

		return nil
	})
}

// DropColumn drop value's `name` column
func (m Migrator) DropColumn(value interface{}, name string) error {
	return m.RunWithValue(value, func(stmt *ormy.Statement) error {
		if stmt.Schema != nil {
			if field := stmt.Schema.LookUpField(name); field != nil {
				name = field.DBName
			}
		}

		return m.DB.Exec(
			"ALTER TABLE ? DROP COLUMN ?", m.CurrentTable(stmt), clause.Column{Name: name},
		).Error
	})
}

// AlterColumn alter value's `field` column's type based on schema definition
func (m Migrator) AlterColumn(value interface{}, field string) error {
	return m.RunWithValue(value, func(stmt *ormy.Statement) error {
		if stmt.Schema != nil {
			if field := stmt.Schema.LookUpField(field); field != nil {
				fieldType := m.FullDataTypeOf(field)
				return m.DB.Exec(
					"ALTER TABLE ? ALTER COLUMN ? TYPE ?",
					m.CurrentTable(stmt), clause.Column{Name: field.DBName}, fieldType,
				).Error
			}
		}
		return fmt.Errorf("failed to look up field with name: %s", field)
	})
}

// HasColumn check has column `field` for value or not
func (m Migrator) HasColumn(value interface{}, field string) bool {
	var count int64
	// A failed lookup counts as not found.
	_ = m.RunWithValue(value, func(stmt *ormy.Statement) error {
		currentDatabase := m.DB.Migrator().CurrentDatabase()
		name := field
		if stmt.Schema != nil {
			if field := stmt.Schema.LookUpField(field); field != nil {
				name = field.DBName
			}
		}

		return m.DB.Raw(
			"SELECT count(*) FROM INFORMATION_SCHEMA.columns WHERE table_schema = ? AND table_name = ? AND column_name = ?",
			currentDatabase, stmt.Table, name,
		).Row().Scan(&count)
	})

	return count > 0
}

// RenameColumn rename value's field name from oldName to newName
func (m Migrator) RenameColumn(value interface{}, oldName, newName string) error {
	return m.RunWithValue(value, func(stmt *ormy.Statement) error {
		if stmt.Schema != nil {
			if field := stmt.Schema.LookUpField(oldName); field != nil {
				oldName = field.DBName
			}

			if field := stmt.Schema.LookUpField(newName); field != nil {
				newName = field.DBName
			}
		}

		return m.DB.Exec(
			"ALTER TABLE ? RENAME COLUMN ? TO ?",
			m.CurrentTable(stmt), clause.Column{Name: oldName}, clause.Column{Name: newName},
		).Error
	})
}

// MigrateColumn migrate column
func (m Migrator) MigrateColumn(value interface{}, field *schema.Field, columnType ormy.ColumnType) error {
	if field.IgnoreMigration {
		return nil
	}

	// found, smart migrate
	fullDataType := strings.TrimSpace(strings.ToLower(m.DB.Migrator().FullDataTypeOf(field).SQL))
	realDataType := strings.ToLower(columnType.DatabaseTypeName())

	if m.typeChanged(field, columnType, fullDataType, realDataType) ||
		m.precisionChanged(field, columnType, fullDataType, realDataType) ||
		(!field.PrimaryKey && (nullableChanged(field, columnType) || defaultChanged(field, columnType) || commentChanged(field, columnType))) {
		if err := m.DB.Migrator().AlterColumn(value, field.DBName); err != nil {
			return err
		}
	}

	return m.DB.Migrator().MigrateColumnUnique(value, field, columnType)
}

// typeChanged compares the type and size of the field with its column.
func (m Migrator) typeChanged(field *schema.Field, columnType ormy.ColumnType, fullDataType, realDataType string) bool {
	if fullDataType == realDataType {
		return false
	}

	if !field.PrimaryKey && !strings.HasPrefix(fullDataType, realDataType) {
		// check type aliases
		for _, alias := range m.DB.Migrator().GetTypeAliases(realDataType) {
			if strings.HasPrefix(fullDataType, alias) {
				return false
			}
		}
		return true
	}
	return sizeChanged(field, columnType, fullDataType)
}

func sizeChanged(field *schema.Field, columnType ormy.ColumnType, fullDataType string) bool {
	length, ok := columnType.Length()
	if length == int64(field.Size) {
		return false
	}
	if length > 0 && field.Size > 0 {
		return true
	}
	// has size in data type and not equal
	// Since the following code is frequently called in the for loop, reg optimization is needed here
	matches2 := regFullDataType.FindAllStringSubmatch(fullDataType, -1)
	return !field.PrimaryKey && len(matches2) == 1 && matches2[0][1] != fmt.Sprint(length) && ok
}

func (m Migrator) precisionChanged(field *schema.Field, columnType ormy.ColumnType, fullDataType, realDataType string) bool {
	precision, scale, ok := columnType.DecimalSize()

	if (realDataType == "decimal" || realDataType == "numeric") &&
		regexp.MustCompile(realDataType+`\(.*\)`).FindString(fullDataType) != "" { // if realDataType has no precision,ignore
		if !ok {
			// Unconstrained numeric columns can report an unknown precision.
			columnTypeName, ok := columnType.ColumnType()
			return ok && strings.EqualFold(columnTypeName, realDataType)
		}
		return !strings.HasPrefix(fullDataType, fmt.Sprintf("%s(%d,%d)", realDataType, precision, scale)) &&
			!strings.HasPrefix(fullDataType, fmt.Sprintf("%s(%d)", realDataType, precision))
	}

	return ok && int64(field.Precision) != precision &&
		regexp.MustCompile(fmt.Sprintf("[^0-9]%d[^0-9]", field.Precision)).MatchString(m.DataTypeOf(field))
}

// nullableChanged reports whether a non-nullable column has to become nullable. The reverse isn't migrated.
func nullableChanged(field *schema.Field, columnType ormy.ColumnType) bool {
	nullable, ok := columnType.Nullable()
	return ok && !nullable && !field.NotNull
}

func defaultChanged(field *schema.Field, columnType ormy.ColumnType) bool {
	currentDefaultNotNull := field.HasDefaultValue && (field.DefaultValueInterface != nil || !strings.EqualFold(field.DefaultValue, "NULL"))
	dv, dvNotNull := columnType.DefaultValue()
	if dvNotNull != currentDefaultNotNull {
		return true // default value -> null, or null -> default value
	}
	if !dvNotNull {
		return false
	}

	switch field.GORMDataType {
	case schema.Time:
		return !strings.EqualFold(strings.TrimSuffix(dv, "()"), strings.TrimSuffix(field.DefaultValue, "()"))
	case schema.Bool:
		v1, _ := strconv.ParseBool(dv)
		v2, _ := strconv.ParseBool(field.DefaultValue)
		return v1 != v2
	case schema.String:
		return dv != field.DefaultValue && dv != strings.Trim(field.DefaultValue, "'\"")
	default:
		return dv != field.DefaultValue
	}
}

func commentChanged(field *schema.Field, columnType ormy.ColumnType) bool {
	comment, ok := columnType.Comment()
	return ok && comment != field.Comment
}

func (m Migrator) MigrateColumnUnique(value interface{}, field *schema.Field, columnType ormy.ColumnType) error {
	unique, ok := columnType.Unique()
	if !ok || field.PrimaryKey {
		return nil // skip primary key
	}
	// By default, ColumnType's Unique is not affected by UniqueIndex, so we don't care about UniqueIndex.
	return m.RunWithValue(value, func(stmt *ormy.Statement) error {
		// We're currently only receiving boolean values on `Unique` tag,
		// so the UniqueConstraint name is fixed
		constraint := m.DB.NamingStrategy.UniqueName(stmt.Table, field.DBName)
		if unique && !field.Unique {
			return m.DB.Migrator().DropConstraint(value, constraint)
		}
		if !unique && field.Unique {
			return m.DB.Migrator().CreateConstraint(value, constraint)
		}
		return nil
	})
}

// ColumnTypes return columnTypes []ormy.ColumnType and execErr error
func (m Migrator) ColumnTypes(value interface{}) ([]ormy.ColumnType, error) {
	columnTypes := make([]ormy.ColumnType, 0)
	execErr := m.RunWithValue(value, func(stmt *ormy.Statement) (err error) {
		rows, err := m.DB.Session(&ormy.Session{}).Table(stmt.Table).Limit(1).Rows()
		if err != nil {
			return err
		}

		defer func() {
			err = rows.Close()
		}()

		var rawColumnTypes []*sql.ColumnType
		rawColumnTypes, err = rows.ColumnTypes()
		if err != nil {
			return err
		}

		for _, c := range rawColumnTypes {
			columnTypes = append(columnTypes, ColumnType{SQLColumnType: c})
		}

		return
	})

	return columnTypes, execErr
}

// CreateView create view from Query in ormy.ViewOption.
// Query in ormy.ViewOption is a [subquery]
//
//	// CREATE VIEW `user_view` AS SELECT * FROM `users` WHERE age > 20
//	q := DB.Model(&User{}).Where("age > ?", 20)
//	DB.Debug().Migrator().CreateView("user_view", ormy.ViewOption{Query: q})
//
//	// CREATE OR REPLACE VIEW `users_view` AS SELECT * FROM `users` WITH CHECK OPTION
//	q := DB.Model(&User{})
//	DB.Debug().Migrator().CreateView("user_view", ormy.ViewOption{Query: q, Replace: true, CheckOption: "WITH CHECK OPTION"})
//
// [subquery]: https://gorm.io/docs/advanced_query.html#SubQuery
func (m Migrator) CreateView(name string, option ormy.ViewOption) error {
	if option.Query == nil {
		return ormy.ErrSubQueryRequired
	}

	sql := new(strings.Builder)
	sql.WriteString("CREATE ")
	if option.Replace {
		sql.WriteString("OR REPLACE ")
	}
	sql.WriteString("VIEW ")
	m.QuoteTo(sql, name)
	sql.WriteString(" AS ")

	m.DB.Statement.AddVar(sql, option.Query)

	if option.CheckOption != "" {
		sql.WriteString(" ")
		sql.WriteString(option.CheckOption)
	}
	return m.DB.Exec(m.Explain(sql.String(), m.DB.Statement.Vars...)).Error
}

// DropView drop view
func (m Migrator) DropView(name string) error {
	return m.DB.Exec("DROP VIEW IF EXISTS ?", clause.Table{Name: name}).Error
}

// GuessConstraintAndTable guess statement's constraint and it's table based on name
//
// Deprecated: use GuessConstraintInterfaceAndTable instead.
func (m Migrator) GuessConstraintAndTable(stmt *ormy.Statement, name string) (*schema.Constraint, *schema.CheckConstraint, string) {
	constraint, table := m.GuessConstraintInterfaceAndTable(stmt, name)
	switch c := constraint.(type) {
	case *schema.Constraint:
		return c, nil, table
	case *schema.CheckConstraint:
		return nil, c, table
	default:
		return nil, nil, table
	}
}

// GuessConstraintInterfaceAndTable guess statement's constraint and it's table based on name
// nolint:cyclop
func (m Migrator) GuessConstraintInterfaceAndTable(stmt *ormy.Statement, name string) (_ schema.ConstraintInterface, table string) {
	if stmt.Schema == nil {
		return nil, stmt.Table
	}

	checkConstraints := stmt.Schema.ParseCheckConstraints()
	if chk, ok := checkConstraints[name]; ok {
		return &chk, stmt.Table
	}

	uniqueConstraints := stmt.Schema.ParseUniqueConstraints()
	if uni, ok := uniqueConstraints[name]; ok {
		return &uni, stmt.Table
	}

	getTable := func(rel *schema.Relationship) string {
		switch rel.Type {
		case schema.HasOne, schema.HasMany:
			return rel.FieldSchema.Table
		case schema.Many2Many:
			return rel.JoinTable.Table
		}
		return stmt.Table
	}

	for _, rel := range stmt.Schema.Relationships.Relations {
		if constraint := rel.ParseConstraint(); constraint != nil && constraint.Name == name {
			return constraint, getTable(rel)
		}
	}

	if field := stmt.Schema.LookUpField(name); field != nil {
		for k := range checkConstraints {
			if checkConstraints[k].Field == field {
				v := checkConstraints[k]
				return &v, stmt.Table
			}
		}

		for k := range uniqueConstraints {
			if uniqueConstraints[k].Field == field {
				v := uniqueConstraints[k]
				return &v, stmt.Table
			}
		}

		for _, rel := range stmt.Schema.Relationships.Relations {
			if constraint := rel.ParseConstraint(); constraint != nil && rel.Field == field {
				return constraint, getTable(rel)
			}
		}
	}

	return nil, stmt.Schema.Table
}

// CreateConstraint create constraint
func (m Migrator) CreateConstraint(value interface{}, name string) error {
	return m.RunWithValue(value, func(stmt *ormy.Statement) error {
		constraint, table := m.GuessConstraintInterfaceAndTable(stmt, name)
		if constraint != nil {
			vars := []interface{}{clause.Table{Name: table}}
			if stmt.TableExpr != nil {
				vars[0] = stmt.TableExpr
			}
			sql, values := constraint.Build()
			return m.DB.Exec("ALTER TABLE ? ADD "+sql, append(vars, values...)...).Error
		}
		return nil
	})
}

// DropConstraint drop constraint
func (m Migrator) DropConstraint(value interface{}, name string) error {
	return m.RunWithValue(value, func(stmt *ormy.Statement) error {
		constraint, table := m.GuessConstraintInterfaceAndTable(stmt, name)
		if constraint != nil {
			name = constraint.GetName()
		}
		return m.DB.Exec("ALTER TABLE ? DROP CONSTRAINT ?", clause.Table{Name: table}, clause.Column{Name: name}).Error
	})
}

// HasConstraint check has constraint or not
func (m Migrator) HasConstraint(value interface{}, name string) bool {
	var count int64
	// A failed lookup counts as not found.
	_ = m.RunWithValue(value, func(stmt *ormy.Statement) error {
		currentDatabase := m.DB.Migrator().CurrentDatabase()
		constraint, table := m.GuessConstraintInterfaceAndTable(stmt, name)
		if constraint != nil {
			name = constraint.GetName()
		}

		return m.DB.Raw(
			"SELECT count(*) FROM INFORMATION_SCHEMA.table_constraints WHERE constraint_schema = ? AND table_name = ? AND constraint_name = ?",
			currentDatabase, table, name,
		).Row().Scan(&count)
	})

	return count > 0
}

// BuildIndexOptions build index options
func (m Migrator) BuildIndexOptions(opts []schema.IndexOption, stmt *ormy.Statement) (results []interface{}) {
	for _, opt := range opts {
		str := stmt.Quote(opt.DBName)
		if opt.Expression != "" {
			str = opt.Expression
		} else if opt.Length > 0 {
			str += fmt.Sprintf("(%d)", opt.Length)
		}

		if opt.Collate != "" {
			str += " COLLATE " + opt.Collate
		}

		if opt.Sort != "" {
			str += " " + opt.Sort
		}
		results = append(results, clause.Expr{SQL: str})
	}
	return
}

// BuildIndexOptionsInterface build index options interface
type BuildIndexOptionsInterface interface {
	BuildIndexOptions([]schema.IndexOption, *ormy.Statement) []interface{}
}

// CreateIndex create index `name`
func (m Migrator) CreateIndex(value interface{}, name string) error {
	return m.RunWithValue(value, func(stmt *ormy.Statement) error {
		if stmt.Schema == nil {
			return errors.New("failed to get schema")
		}
		if idx := stmt.Schema.LookIndex(name); idx != nil {
			opts := m.DB.Migrator().(BuildIndexOptionsInterface).BuildIndexOptions(idx.Fields, stmt)
			values := []interface{}{clause.Column{Name: idx.Name}, m.CurrentTable(stmt), opts}

			createIndexSQL := "CREATE "
			if idx.Class != "" {
				createIndexSQL += idx.Class + " "
			}
			createIndexSQL += "INDEX ? ON ??"

			if idx.Type != "" {
				createIndexSQL += " USING " + idx.Type
			}

			if idx.Comment != "" {
				createIndexSQL += fmt.Sprintf(" COMMENT '%s'", idx.Comment)
			}

			if idx.Option != "" {
				createIndexSQL += " " + idx.Option
			}

			return m.DB.Exec(createIndexSQL, values...).Error
		}

		return fmt.Errorf("failed to create index with name %s", name)
	})
}

// DropIndex drop index `name`
func (m Migrator) DropIndex(value interface{}, name string) error {
	return m.RunWithValue(value, func(stmt *ormy.Statement) error {
		if stmt.Schema != nil {
			if idx := stmt.Schema.LookIndex(name); idx != nil {
				name = idx.Name
			}
		}

		return m.DB.Exec("DROP INDEX ? ON ?", clause.Column{Name: name}, m.CurrentTable(stmt)).Error
	})
}

// HasIndex check has index `name` or not
func (m Migrator) HasIndex(value interface{}, name string) bool {
	var count int64
	// A failed lookup counts as not found.
	_ = m.RunWithValue(value, func(stmt *ormy.Statement) error {
		currentDatabase := m.DB.Migrator().CurrentDatabase()
		if stmt.Schema != nil {
			if idx := stmt.Schema.LookIndex(name); idx != nil {
				name = idx.Name
			}
		}

		return m.DB.Raw(
			"SELECT count(*) FROM information_schema.statistics WHERE table_schema = ? AND table_name = ? AND index_name = ?",
			currentDatabase, stmt.Table, name,
		).Row().Scan(&count)
	})

	return count > 0
}

// RenameIndex rename index from oldName to newName
func (m Migrator) RenameIndex(value interface{}, oldName, newName string) error {
	return m.RunWithValue(value, func(stmt *ormy.Statement) error {
		return m.DB.Exec(
			"ALTER TABLE ? RENAME INDEX ? TO ?",
			m.CurrentTable(stmt), clause.Column{Name: oldName}, clause.Column{Name: newName},
		).Error
	})
}

// CurrentDatabase returns current database name
func (m Migrator) CurrentDatabase() (name string) {
	m.DB.Raw("SELECT DATABASE()").Row().Scan(&name)
	return
}

// ReorderModels reorder models according to constraint dependencies
func (m Migrator) ReorderModels(values []interface{}, autoAdd bool) (results []interface{}) {
	o := modelOrderer{
		db: m.DB, autoAdd: autoAdd,
		parsedSchemas: map[*schema.Schema]bool{},
		models:        map[string]modelDependency{},
		orderedNames:  map[string]bool{},
	}

	for _, value := range values {
		if v, ok := value.(string); ok {
			results = append(results, v)
		} else {
			o.parse(value, true)
		}
	}

	for _, name := range o.names {
		o.insert(name)
	}

	for _, name := range o.ordered {
		results = append(results, o.models[name].Dest)
	}
	return
}

type modelDependency struct {
	*ormy.Statement
	depends []*schema.Schema
}

// modelOrderer orders models so that each comes after the ones it depends on.
type modelOrderer struct {
	db            *ormy.DB
	autoAdd       bool // also add the models that the given ones depend on
	parsedSchemas map[*schema.Schema]bool
	models        map[string]modelDependency // by table name
	names         []string
	ordered       []string
	orderedNames  map[string]bool
}

func (o *modelOrderer) parse(value interface{}, addToList bool) {
	dep := modelDependency{
		Statement: &ormy.Statement{DB: o.db, Dest: value},
	}
	// support for special table name
	if err := dep.ParseWithSpecialTableName(value, o.db.Statement.Table); err != nil {
		o.db.Logger.Error(context.Background(), "failed to parse value %#v, got error %v", value, err)
	}
	if _, ok := o.parsedSchemas[dep.Schema]; ok {
		return
	}
	o.parsedSchemas[dep.Schema] = true

	var related []interface{}
	if o.autoAdd && !o.db.IgnoreRelationshipsWhenMigrating {
		dep.depends, related = parseRelations(dep.Schema)
	}

	o.models[dep.Schema.Table] = dep

	if addToList {
		o.names = append(o.names, dep.Schema.Table)
	}

	for _, model := range related {
		o.parse(model, o.autoAdd)
	}
}

// parseRelations returns the schemas that s has foreign keys to, and new values of the models that its many to many
// relations bring along: join tables and models that reference s or have disabled constraints.
func parseRelations(s *schema.Schema) (depends []*schema.Schema, related []interface{}) {
	var many2many []*schema.Relationship
	beDependedOn := map[*schema.Schema]bool{}

	for _, rel := range s.Relationships.Relations {
		if rel.Field.IgnoreMigration {
			continue
		}
		if c := rel.ParseConstraint(); c != nil && c.Schema == s && c.Schema != c.ReferenceSchema {
			depends = append(depends, c.ReferenceSchema)
		}
		if rel.Type == schema.HasOne || rel.Type == schema.HasMany {
			beDependedOn[rel.FieldSchema] = true
		}
		if rel.JoinTable != nil {
			many2many = append(many2many, rel)
		}
	}

	return depends, many2ManyModels(many2many, beDependedOn)
}

func many2ManyModels(rels []*schema.Relationship, beDependedOn map[*schema.Schema]bool) (models []interface{}) {
	for _, rel := range rels {
		if beDependedOn[rel.FieldSchema] || rel.Field.TagSettings["CONSTRAINT"] == "-" {
			models = append(models, reflect.New(rel.FieldSchema.ModelType).Interface())
		}

		models = append(models, reflect.New(rel.JoinTable.ModelType).Interface())
	}
	return models
}

func (o *modelOrderer) insert(name string) {
	if _, ok := o.orderedNames[name]; ok {
		return // avoid loop
	}
	o.orderedNames[name] = true

	if o.autoAdd {
		for _, d := range o.models[name].depends {
			if _, ok := o.models[d.Table]; !ok {
				o.parse(reflect.New(d.ModelType).Interface(), o.autoAdd)
			}
			o.insert(d.Table)
		}
	}

	o.ordered = append(o.ordered, name)
}

// CurrentTable returns current statement's table expression
func (m Migrator) CurrentTable(stmt *ormy.Statement) interface{} {
	if stmt.TableExpr != nil {
		return *stmt.TableExpr
	}
	return clause.Table{Name: stmt.Table}
}

// GetIndexes return Indexes []ormy.Index and execErr error
func (m Migrator) GetIndexes(dst interface{}) ([]ormy.Index, error) {
	return nil, errors.New("not support")
}

// GetTypeAliases return database type aliases
func (m Migrator) GetTypeAliases(databaseTypeName string) []string {
	return nil
}

// TableType return tableType ormy.TableType and execErr error
func (m Migrator) TableType(dst interface{}) (ormy.TableType, error) {
	return nil, errors.New("not support")
}
