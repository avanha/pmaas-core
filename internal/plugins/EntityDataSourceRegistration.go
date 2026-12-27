package plugins

import (
	"reflect"

	"github.com/avanha/pmaas-spi"
)

// EntityDataSourceRegistration is a data source a plugin registered for the entities of a type (see
// spi.IPMAASContainer.RegisterEntityDataSource).
type EntityDataSourceRegistration struct {
	EntityType reflect.Type
	Name       string
	Source     spi.EntityDataSourceFunc
}
