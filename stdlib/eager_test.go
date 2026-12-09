package stdlib

import (
	"testing"
	"fmt"
	"github.com/DATA-DOG/go-sqlmock"
)

func TestEagerLoadingZip(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("an error '%s' was not expected when opening a stub database connection", err)
	}
	defer db.Close()

	wdb := NewDatabaseFromDB(db)
	
	// Mock the parent query
	// SELECT * FROM users WHERE status = 'active'
	parentRows := sqlmock.NewRows([]string{"id", "name", "status"}).
		AddRow(1, "Alice", "active").
		AddRow(2, "Bob", "active")
		
	mock.ExpectQuery("SELECT \\* FROM users WHERE status = \\?").
		WithArgs("active").
		WillReturnRows(parentRows)
		
	// Mock the eager child query
	// SELECT * FROM posts WHERE user_id IN (?, ?)
	childRows := sqlmock.NewRows([]string{"id", "user_id", "title"}).
		AddRow(10, 1, "Alice Post 1").
		AddRow(11, 2, "Bob Post 1").
		AddRow(12, 1, "Alice Post 2")
		
	mock.ExpectQuery("SELECT \\* FROM posts WHERE user_id IN \\(\\?, \\?\\)").
		WithArgs("1", "2").
		WillReturnRows(childRows)
		
	// Execute the builder
	qb := wdb.Builder("users").Where("status", "active", "=").With("posts", "id", "posts", "user_id")
	results := qb.Get()
	
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("there were unfulfilled expectations: %s", err)
	}
	
	if len(results) != 2 {
		t.Fatalf("expected 2 users, got %d", len(results))
	}
	
	// Check Alice's posts
	alicePosts, ok := results[0]["posts"].([]map[string]interface{})
	if !ok {
		t.Fatalf("Alice's posts not zipped correctly or wrong type")
	}
	if len(alicePosts) != 2 {
		t.Errorf("expected 2 posts for Alice, got %d", len(alicePosts))
	}
	if alicePosts[0]["title"] != "Alice Post 1" || alicePosts[1]["title"] != "Alice Post 2" {
		t.Errorf("Alice's posts contents incorrect")
	}
	
	// Check Bob's posts
	bobPosts, ok := results[1]["posts"].([]map[string]interface{})
	if !ok {
		t.Fatalf("Bob's posts not zipped correctly or wrong type")
	}
	if len(bobPosts) != 1 {
		t.Errorf("expected 1 post for Bob, got %d", len(bobPosts))
	}
	if bobPosts[0]["title"] != "Bob Post 1" {
		t.Errorf("Bob's posts contents incorrect")
	}
}

func TestEagerLoadingConnectionDrop(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("an error '%s' was not expected when opening a stub database connection", err)
	}
	defer db.Close()

	wdb := NewDatabaseFromDB(db)
	
	// Mock the parent query
	parentRows := sqlmock.NewRows([]string{"id", "name", "status"}).
		AddRow(1, "Alice", "active").
		AddRow(2, "Bob", "active")
		
	mock.ExpectQuery("SELECT \\* FROM users WHERE status = \\?").
		WithArgs("active").
		WillReturnRows(parentRows)
		
	// Inject a connection error on the eager load query
	mock.ExpectQuery("SELECT \\* FROM posts WHERE user_id IN \\(\\?, \\?\\)").
		WithArgs("1", "2").
		WillReturnError(fmt.Errorf("simulated connection drop"))
		
	qb := wdb.Builder("users").Where("status", "active", "=").With("posts", "id", "posts", "user_id")
	results := qb.Get()
	
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("there were unfulfilled expectations: %s", err)
	}
	
	// The results should still be returned, but the eager loaded relations will be missing or empty
	if len(results) != 2 {
		t.Fatalf("expected 2 users despite connection drop, got %d", len(results))
	}
	
	// The posts array should be nil or empty because the query failed
	if posts, ok := results[0]["posts"]; ok {
		if arr, isArr := posts.([]map[string]interface{}); isArr && len(arr) > 0 {
			t.Errorf("expected empty posts array due to connection drop, got %v", arr)
		}
	}
}
