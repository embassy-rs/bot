package migrations

import (
	"github.com/sqlbunny/sqlbunny/runtime/migration"
	"github.com/sqlbunny/sqlbunny/sqlschema/operations"
)

func init() {
	Store.Register(&migration.Migration{
		Name: "00003_ef0f25",
		Dependencies: []string{
			"00002_43f374",
		},
		Operations: []operations.Operation{
			operations.CreateTable{
				SchemaName: "",
				TableName:  "contributor_notice",
				Columns: []operations.Column{
					operations.Column{
						Name:     "author",
						Type:     "text",
						Default:  "''",
						Nullable: false,
					},
					operations.Column{
						Name:     "notice_id",
						Type:     "text",
						Default:  "''",
						Nullable: false,
					},
					operations.Column{
						Name:     "notified_at",
						Type:     "timestamptz",
						Default:  "'0001-01-01 00:00:00+00'",
						Nullable: false,
					},
					operations.Column{
						Name:     "owner",
						Type:     "text",
						Default:  "''",
						Nullable: false,
					},
				},
			},
			operations.AlterTable{
				SchemaName: "",
				TableName:  "contributor_notice",
				Ops: []operations.AlterTableSuboperation{
					operations.AlterTableCreatePrimaryKey{
						Columns: []string{
							"owner",
							"author",
							"notice_id",
						},
					},
				},
			},
		},
		Transaction: false,
	})
}
