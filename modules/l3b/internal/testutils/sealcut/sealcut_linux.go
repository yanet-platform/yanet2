// Package sealcut pauses only the disposable FD3 test writer.
package sealcut

/*
#include <unistd.h>
static unsigned selected;
static void arm(unsigned block) {selected=block;}
void l3b_test_unsealed(unsigned block) {
	if(block!=selected)return;
	if(write(STDOUT_FILENO,"cut\n",4)!=4)_exit(1);
	for(;;)pause();
}
*/
import "C"

func Arm(block uint32) { C.arm(C.uint(block)) }
