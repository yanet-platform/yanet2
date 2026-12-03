typedef enum { color_red = 1, color_blue = 2 } color;
typedef const color qualified_color;
typedef struct {
	int value;
} item;
typedef const item qualified_item;

struct qualified_root {
	const color choice;
	volatile color status;
	const item data;
	qualified_color nested_choice;
	qualified_item nested_data;
};

int
main(void) {
	return 0;
}
