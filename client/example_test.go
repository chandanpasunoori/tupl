package client_test

import (
	"context"
	"fmt"
	"os"

	"github.com/chandanpasunoori/zbar"
	"github.com/chandanpasunoori/zbar/client"
)

// Grant, then check at least as fresh as the grant, so the check sees it.
func Example() {
	ctx := context.Background()
	c := client.New("http://localhost:8080", os.Getenv("ZBAR_KEY"))
	tok, err := c.Grant(ctx, zbar.User("alice").As("editor").On("document", "readme"))
	if err != nil {
		fmt.Println(zbar.CodeOf(err), err)
		return
	}
	ok, err := c.Using(zbar.AtLeast(tok)).Check(ctx, zbar.User("alice").Can("edit").On("document", "readme"))
	fmt.Println(ok, err)
}

// The same code runs embedded or against a server.
func Example_either() {
	var z zbar.API = client.New("http://localhost:8080", os.Getenv("ZBAR_KEY"))
	for id, err := range z.Lookup(context.Background(), zbar.User("alice").Can("view").All("document")) {
		if err != nil {
			fmt.Println(err)
			break
		}
		fmt.Println(id)
	}
}
